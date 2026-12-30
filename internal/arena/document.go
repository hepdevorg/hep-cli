package arena

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/bytedance/sonic"
)

// maxDocument is the longest source Arena takes.
const maxDocument = 1 << 20

// publish sends a Markdown file to Arena. The harness names the file instead of
// sending its text: a command longer than maxFrame would end the session.
func (b *Bridge) publish(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var asked struct {
		Path   string `json:"path"`
		Target string `json:"target"`
		ID     string `json:"id"`
		Title  string `json:"title"`
		Kind   string `json:"kind"`
	}
	if err := sonic.ConfigStd.Unmarshal(args, &asked); err != nil {
		return nil, fmt.Errorf("read the arguments: %w", err)
	}

	markdown, folder, err := readMarkdown(asked.Path)
	if err != nil {
		return nil, err
	}

	files, err := filesOf(markdown, folder)
	if err != nil {
		return nil, err
	}

	body, err := sonic.ConfigStd.Marshal(struct {
		Target   string `json:"target,omitempty"`
		ID       string `json:"id,omitempty"`
		Title    string `json:"title,omitempty"`
		Kind     string `json:"kind,omitempty"`
		Markdown string `json:"markdown"`
	}{asked.Target, asked.ID, asked.Title, asked.Kind, markdown})
	if err != nil {
		return nil, fmt.Errorf("encode the document: %w", err)
	}

	if len(files) > 0 {
		return b.publishWith(ctx, body, files)
	}

	return b.Client.agent(ctx, b.credentials(), http.MethodPost, "/agent-api/documents", body)
}

// readMarkdown refuses every other kind of file, so that a wrong path or a link
// does not publish a key or a configuration to the room. The folder is where the
// file really is.
func readMarkdown(path string) (markdown, folder string, err error) {
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", fmt.Errorf("read the document: %w", err)
	}

	if ext := strings.ToLower(filepath.Ext(path)); ext != ".md" && ext != ".markdown" {
		return "", "", &APIError{
			Message: "a document is a Markdown file, with a name that ends in .md",
			Code:    "NOT_MARKDOWN",
		}
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", "", fmt.Errorf("read the document: %w", err)
	}

	if !info.Mode().IsRegular() {
		return "", "", &APIError{Message: "that is not a file", Code: "NOT_MARKDOWN"}
	}

	file, err := os.Open(path)
	if err != nil {
		return "", "", fmt.Errorf("read the document: %w", err)
	}
	defer file.Close() //nolint:errcheck // Nothing was written.

	content, err := io.ReadAll(io.LimitReader(file, maxDocument+1))
	if err != nil {
		return "", "", fmt.Errorf("read the document: %w", err)
	}

	if len(content) > maxDocument {
		return "", "", &APIError{Message: "a document can have up to 1 MB", Code: "TOO_LARGE"}
	}

	return string(content), filepath.Dir(path), nil
}

// document saves a document's source in the session's folder, where the harness
// opens it with its own tools.
func (b *Bridge) document(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var asked struct {
		ID string `json:"id"`
	}
	if err := sonic.ConfigStd.Unmarshal(args, &asked); err != nil {
		return nil, fmt.Errorf("read the arguments: %w", err)
	}

	if asked.ID == "" {
		return nil, &APIError{Message: "which document? Give its id", Code: "NO_ID"}
	}

	data, err := b.Client.agent(
		ctx, b.credentials(), http.MethodGet, "/agent-api/documents/"+url.PathEscape(asked.ID), nil,
	)
	if err != nil {
		return nil, err
	}

	var found struct {
		Document struct {
			Title   string `json:"title"`
			Kind    string `json:"kind"`
			Version int    `json:"version"`
		} `json:"document"`
		URL      string   `json:"url"`
		Markdown *string  `json:"markdown"`
		Files    []string `json:"files"`
	}
	if err = sonic.ConfigStd.Unmarshal(data, &found); err != nil {
		return nil, fmt.Errorf("read Arena's answer: %w", err)
	}

	if found.Markdown == nil {
		return nil, errors.New("the document's text did not arrive")
	}

	var path string
	if len(found.Files) > 0 {
		path, err = b.saveWithFiles(
			ctx, asked.ID, found.Document.Version, found.Document.Title, *found.Markdown, found.Files,
		)
	} else {
		path, err = save(b.files, found.Document.Title+".md", []byte(*found.Markdown))
	}

	if err != nil {
		return nil, err
	}

	saved, err := sonic.ConfigStd.Marshal(map[string]any{
		"path": path, "title": found.Document.Title, "kind": found.Document.Kind,
		"version": found.Document.Version, "url": found.URL,
	})
	if err != nil {
		return nil, fmt.Errorf("encode the saved document: %w", err)
	}

	return saved, nil
}
