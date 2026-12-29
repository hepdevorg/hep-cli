package arena_test

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// folder writes files by their path and returns where they are.
func folder(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()

	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := errors.Join(
			os.MkdirAll(filepath.Dir(path), 0o700),
			os.WriteFile(path, []byte(content), 0o600),
		); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// parts reads a form: its fields by name and its files by their full name.
func parts(t *testing.T, body []byte) map[string]string {
	t.Helper()

	first, _, _ := bytes.Cut(body, []byte("\r\n"))
	form := multipart.NewReader(bytes.NewReader(body), strings.TrimPrefix(string(first), "--"))
	found := map[string]string{}

	for {
		part, err := form.NextPart()
		if errors.Is(err, io.EOF) {
			return found
		}

		if err != nil {
			t.Fatalf("not a form: %v in %.200q", err, body)
		}

		content, err := io.ReadAll(part)
		_, params, named := mime.ParseMediaType(part.Header.Get("Content-Disposition"))

		if err = errors.Join(err, named); err != nil {
			t.Fatal(err)
		}

		// Part.FileName leaves out the folders.
		name := params["filename"]
		if name == "" {
			name = params["name"]
		}

		found[name] = string(content)
	}
}

func TestADocumentBringsWhatItShows(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{"/agent-api/documents": {http.StatusCreated, `{"url":"https://arena/doc"}`}})
	r.online()

	dir := folder(t, map[string]string{
		"doc.md": strings.Join([]string{
			"[![Parts](img/gr%C3%B6%C3%9Fe-light.svg)](./parts.html)",
			"![Again](./img/größe-light.svg) ![Alone](one.png)",
			"![Elsewhere](https://example.com/x.png) [Site](missing.html) [Code](main.go) [Root](/etc/a.html)",
			"See [the guide](../guide.html)",
			"```md\n![Example](example.svg)\n```",
		}, "\n\n"),
		"img/größe-light.svg": "light", "img/größe-dark.svg": "dark", "parts.html": "page", "one.png": "one",
		"main.go": "code", "example.svg": "not shown", "other.png": "not shown",
	})

	r.command(line{"id": "1", "op": "publish", "args": line{"path": filepath.Join(dir, "doc.md"), "title": "Parts"}})

	if got := r.event("result"); got["ok"] != true {
		t.Fatalf("answered %v", got)
	}

	sent := parts(t, next(t, r.bodies, "the form"))
	if fields := decode(t, []byte(sent["document"])); fields["title"] != "Parts" {
		t.Fatalf("sent %v", fields)
	}

	delete(sent, "document")

	want := map[string]string{
		"img/größe-light.svg": "light", "img/größe-dark.svg": "dark", "parts.html": "page", "one.png": "one",
	}
	if !maps.Equal(sent, want) {
		t.Fatalf("sent the files %q", slices.Sorted(maps.Keys(sent)))
	}
}

func TestADocumentDoesNotBringOtherFiles(t *testing.T) {
	t.Parallel()

	dir := folder(t, map[string]string{
		".env": "KEY=secret", "secret.svg": "secret", "key.pem": "secret",
		"docs/big.png": strings.Repeat("x", 5<<20+1),
	})
	// A repository from someone else can contain such links.
	if err := errors.Join(
		os.Symlink(filepath.Join(dir, ".env"), filepath.Join(dir, "docs", "outside.svg")),
		os.Symlink("big.png", filepath.Join(dir, "docs", "inside.png")),
		os.Symlink(dir, filepath.Join(dir, "docs", "up")),
	); err != nil {
		t.Fatal(err)
	}

	r := join(t, nil)
	r.online()

	for _, shown := range []string{
		"![x](gone.png)", "![x](../secret.svg)", "![x](outside.svg)", "![x](inside.png)", "![x](up/secret.svg)",
		"![x](../key.pem)", "![x](big.png)", "[x](../secret.html) ![x](gone.png)",
	} {
		path := filepath.Join(dir, "docs", "doc.md")
		if err := os.WriteFile(path, []byte(shown), 0o600); err != nil {
			t.Fatal(err)
		}

		r.command(line{"id": "1", "op": "publish", "args": line{"path": path, "title": "T"}})

		if got := r.event("result"); got["ok"] == true || got["code"] != "DOCUMENT_FILE" {
			t.Errorf("%s: answered %v", shown, got)
		}
	}

	if len(r.calls) > 0 {
		t.Fatalf("Arena was asked for %v", <-r.calls)
	}
}

func TestADocumentIsSavedWithItsFiles(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{
		"/agent-api/documents/d1": {
			http.StatusOK,
			`{"document":{"title":"Parts","version":3},"markdown":"![x](img/a.svg)","files":["img/a.svg"]}`,
		},
		"/agent-api/documents/d1/file?name=img%2Fa.svg&version=3": {http.StatusOK, "<svg/>"},
		"/agent-api/documents/d1/file":                            {http.StatusOK, "of a later version"},
		"/agent-api/documents/d2": {
			http.StatusOK, `{"document":{"title":"Bad"},"markdown":"x","files":["../../a.svg"]}`,
		},
		"/agent-api/documents/d2/file": {http.StatusOK, "<svg/>"},
	})
	r.online()
	r.command(line{"id": "1", "op": "document", "args": line{"id": "d1"}})

	got := r.event("result")

	data, ok := got["data"].(map[string]any)
	if !ok {
		t.Fatalf("answered %v", got)
	}

	path, ok := data["path"].(string)
	if !ok {
		t.Fatalf("answered %v", got)
	}

	content, err := os.ReadFile(filepath.Join(filepath.Dir(path), "img", "a.svg"))
	if err != nil || string(content) != "<svg/>" {
		t.Fatalf("saved %q beside %q, %v", content, path, err)
	}

	r.command(line{"id": "2", "op": "document", "args": line{"id": "d2"}})

	if got = r.event("result"); got["ok"] == true {
		t.Fatalf("a file left the folder: %v", got)
	}
}
