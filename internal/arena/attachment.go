package arena

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/bytedance/sonic"
)

// maxFileName keeps a saved name within what every file system takes.
const maxFileName = 100

// savedFile tells the harness where an attachment is.
type savedFile struct {
	// Path is empty for a document that is too large to send. Its text may not be.
	Path      string `json:"path,omitempty"`
	Filename  string `json:"filename"`
	MimeType  string `json:"mimeType"`
	SizeBytes int    `json:"sizeBytes"`
	// TextPath is where the text of a document is, as Markdown. Without one, NoText says why.
	TextPath string `json:"textPath,omitempty"`
	// TextNote is Arena's warning that the text comes from other people.
	TextNote string `json:"textNote,omitempty"`
	NoText   string `json:"noText,omitempty"`
}

// attachment saves a file from a message in the session's folder, where the
// harness opens it with its own tools. Few harnesses can open a Word file, so
// the text of a document is saved too.
func (b *Bridge) attachment(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	data, err := b.Client.agent(ctx, b.credentials(), http.MethodGet, "/agent-api/attachment/view", args)
	if err != nil {
		return nil, err
	}

	var file struct {
		Filename  string  `json:"filename"`
		MimeType  string  `json:"mimeType"`
		SizeBytes int     `json:"sizeBytes"`
		Content   *[]byte `json:"base64"`
	}
	if err = sonic.ConfigStd.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("read Arena's answer: %w", err)
	}

	result := savedFile{Filename: file.Filename, MimeType: file.MimeType, SizeBytes: file.SizeBytes}

	if file.Content != nil {
		if result.Path, err = save(b.files, file.Filename, *file.Content); err != nil {
			return nil, err
		}

		result.SizeBytes = len(*file.Content)
	}

	if kind, _, _ := strings.Cut(file.MimeType, "/"); !slices.Contains([]string{"image", "video", "audio"}, kind) {
		b.addText(ctx, args, &result)
	}

	if result.Path == "" && result.TextPath == "" && result.NoText == "" {
		return nil, &APIError{Message: "the file is too large to open from here", Code: "TOO_LARGE"}
	}

	saved, err := sonic.ConfigStd.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("encode the saved file: %w", err)
	}

	return saved, nil
}

// addText saves the text that Arena reads in a document, or says why there is none.
// It fails nothing, because the file itself may be there. A file that is no
// document gets neither.
func (b *Bridge) addText(ctx context.Context, args json.RawMessage, file *savedFile) {
	const failed = "the text could not be loaded now; ask again later"

	data, err := b.Client.agent(ctx, b.credentials(), http.MethodGet, "/agent-api/attachment/text", args)
	if refused, known := errors.AsType[*APIError](err); known &&
		(refused.Status == http.StatusNotFound || refused.Status == http.StatusNotImplemented) {
		// An Arena that converts nothing.
		return
	}

	if err != nil {
		file.NoText = failed

		return
	}

	var text struct {
		Markdown   *string `json:"markdown"`
		Note       string  `json:"note"`
		NoText     string  `json:"noText"`
		Converting bool    `json:"converting"`
	}
	if err = sonic.ConfigStd.Unmarshal(data, &text); err != nil {
		file.NoText = failed

		return
	}

	switch {
	case text.Converting:
		// Not waited for: the session's other commands come after this one.
		file.NoText = "Arena is still reading the file; ask again in a moment"
	case text.Markdown != nil:
		if file.TextPath, err = save(b.files, file.Filename+".md", []byte(*text.Markdown)); err != nil {
			file.NoText = failed

			return
		}

		file.TextNote = text.Note
	case text.NoText != "unsupported":
		file.NoText = text.NoText
	}
}

// save writes content to a new file in dir that only this user can read. The
// name comes from other people, so it only labels the file.
func save(dir, name string, content []byte) (path string, err error) {
	file, err := os.CreateTemp(dir, "*-"+safeName(name))
	if err != nil {
		return "", fmt.Errorf("save the file: %w", err)
	}

	_, err = file.Write(content)
	if closed := file.Close(); err == nil {
		err = closed
	}

	if err != nil {
		return "", fmt.Errorf("save the file: %w", err)
	}

	return file.Name(), nil
}

// safeName keeps the end of a long name, which has the extension.
func safeName(name string) string {
	safe := strings.Map(func(r rune) rune {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) || strings.ContainsRune("._-", r) {
			return r
		}

		return '-'
	}, name)

	return safe[max(0, len(safe)-maxFileName):]
}
