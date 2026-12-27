package arena

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"unicode"

	"github.com/bytedance/sonic"
)

// maxFileName keeps a saved name within what every file system takes.
const maxFileName = 100

// savedFile tells the harness where an attachment is.
type savedFile struct {
	Path      string `json:"path"`
	Filename  string `json:"filename"`
	MimeType  string `json:"mimeType"`
	SizeBytes int    `json:"sizeBytes"`
}

// attachment saves a file from a message in the session's folder, where the
// harness opens it with its own tools.
func (b *Bridge) attachment(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	data, err := b.Client.agent(ctx, b.credentials(), http.MethodGet, "/agent-api/attachment/view", args)
	if err != nil {
		return nil, err
	}

	var file struct {
		Filename string  `json:"filename"`
		MimeType string  `json:"mimeType"`
		Content  *[]byte `json:"base64"`
	}
	if err = sonic.ConfigStd.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("read Arena's answer: %w", err)
	}

	if file.Content == nil {
		return nil, &APIError{Message: "the file is too large to open from here", Code: "TOO_LARGE"}
	}

	path, err := save(b.files, file.Filename, *file.Content)
	if err != nil {
		return nil, err
	}

	saved, err := sonic.ConfigStd.Marshal(savedFile{
		Path: path, Filename: file.Filename, MimeType: file.MimeType, SizeBytes: len(*file.Content),
	})
	if err != nil {
		return nil, fmt.Errorf("encode the saved file: %w", err)
	}

	return saved, nil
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
