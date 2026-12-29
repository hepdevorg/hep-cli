package arena

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// maxDocumentFile is the largest picture or page Arena takes with a document.
const maxDocumentFile = 5 << 20

// documentFile is a picture or a page that a document shows, under its address
// in the text.
type documentFile struct {
	name    string
	content []byte
}

// filesOf reads what the text shows from the document's own folder: its
// pictures, the pages it links to, and each picture's sibling for the other
// theme. A missing picture is refused, because people would see a gap.
func filesOf(markdown, folder string) ([]documentFile, error) {
	pictures, pages := addressesIn([]byte(markdown))
	if len(pictures)+len(pages) == 0 {
		return nil, nil
	}

	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, fmt.Errorf("open the document's folder: %w", err)
	}
	defer root.Close() //nolint:errcheck // Nothing was written.

	var files []documentFile

	add := func(name string) error {
		if slices.ContainsFunc(files, func(file documentFile) bool { return file.name == name }) {
			return nil
		}

		content, err := readFile(root, name)
		if err == nil {
			files = append(files, documentFile{name, content})
		}

		return err
	}

	for _, name := range pictures {
		if err = add(name); err != nil {
			return nil, refusedFile(name, err)
		}

		if other := inOtherTheme(name); other != "" {
			if err = add(other); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, refusedFile(other, err)
			}
		}
	}

	for _, name := range pages {
		// A link can also lead to a page of a website that is not here.
		if err = add(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, refusedFile(name, err)
		}
	}

	return files, nil
}

// addressesIn finds the pictures and the HTML pages that the text names by an
// address below its own folder.
func addressesIn(markdown []byte) (pictures, pages []string) {
	parsed := goldmark.New().Parser().Parse(text.NewReader(markdown))

	//nolint:errcheck // The walker returns no error.
	_ = ast.Walk(parsed, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}

		switch node := node.(type) {
		case *ast.Image:
			if name := localName(node.Destination); name != "" {
				pictures = append(pictures, name)
			}
		case *ast.Link:
			name := localName(node.Destination)

			// A link may lead out of the folder, and stays a link then.
			ext := strings.ToLower(path.Ext(name))
			if (ext == ".html" || ext == ".htm") && filepath.IsLocal(filepath.FromSlash(name)) {
				pages = append(pages, name)
			}
		}

		return ast.WalkContinue, nil
	})

	return pictures, pages
}

// localName is the file that a relative address means, or "" for any other
// address.
func localName(destination []byte) string {
	address, err := url.Parse(string(destination))
	if err != nil {
		// A percent sign that belongs to the name.
		address = &url.URL{Path: string(destination)}
	}

	if address.Scheme != "" || address.Host != "" || address.Path == "" || strings.HasPrefix(address.Path, "/") {
		return ""
	}

	return path.Clean(address.Path)
}

// inOtherTheme names the sibling of a picture that ends in -light or -dark.
func inOtherTheme(name string) string {
	ext := path.Ext(name)

	stem := strings.TrimSuffix(name, ext)
	if light, found := strings.CutSuffix(stem, "-light"); found {
		return light + "-dark" + ext
	}

	if dark, found := strings.CutSuffix(stem, "-dark"); found {
		return dark + "-light" + ext
	}

	return ""
}

var (
	errNotPicture = errors.New("a document can bring pictures (SVG, PNG, JPEG, GIF, WebP, AVIF) and HTML pages")
	errTooLarge   = fmt.Errorf("it is larger than %d MB", maxDocumentFile>>20)
)

// readFile reads one file inside root. A link is refused, also to a file in the
// same folder: a repository from someone else can disguise a key as a picture.
func readFile(root *os.Root, name string) ([]byte, error) {
	switch strings.ToLower(path.Ext(name)) {
	case ".svg", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".html", ".htm":
	default:
		return nil, errNotPicture
	}

	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return nil, errors.New("it is outside the document's folder")
	}

	info, err := root.Lstat(filepath.FromSlash(name))
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() {
		return nil, errors.New("it is a link or a folder, not a file")
	}

	file, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return nil, err
	}
	defer file.Close() //nolint:errcheck // Nothing was written.

	content, err := io.ReadAll(io.LimitReader(file, maxDocumentFile+1))
	if err == nil && len(content) > maxDocumentFile {
		err = errTooLarge
	}

	return content, err
}

func refusedFile(name string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		err = errors.New("it is not in the document's folder")
	}

	return &APIError{Message: fmt.Sprintf("the document shows %s: %v", name, err), Code: "DOCUMENT_FILE"}
}

// publishWith sends the document as a form, with its files after it.
func (b *Bridge) publishWith(ctx context.Context, document []byte, files []documentFile) ([]byte, error) {
	var body bytes.Buffer

	form := multipart.NewWriter(&body)
	if err := form.WriteField("document", string(document)); err != nil {
		return nil, fmt.Errorf("encode the document: %w", err)
	}

	for _, file := range files {
		part, err := form.CreateFormFile("file", file.name)
		if err == nil {
			_, err = part.Write(file.content)
		}

		if err != nil {
			return nil, fmt.Errorf("encode the document: %w", err)
		}
	}

	if err := form.Close(); err != nil {
		return nil, fmt.Errorf("encode the document: %w", err)
	}

	as := b.credentials()

	return b.Client.send(
		ctx, http.MethodPost, "/agent-api/documents", as.Token, as.ID, form.FormDataContentType(), body.Bytes(),
	)
}

// saveWithFiles saves a document in a folder of its own, with its files where
// the text expects them.
func (b *Bridge) saveWithFiles(
	ctx context.Context, id string, version int, title, markdown string, names []string,
) (string, error) {
	folder, err := os.MkdirTemp(b.files, "*-"+safeName(title))
	if err != nil {
		return "", fmt.Errorf("save the document: %w", err)
	}

	root, err := os.OpenRoot(folder)
	if err != nil {
		return "", fmt.Errorf("save the document: %w", err)
	}
	defer root.Close() //nolint:errcheck // Each file is closed by itself.

	for _, name := range names {
		// Someone can publish a new version meanwhile, with other files.
		asked, err := sonic.ConfigStd.Marshal(map[string]string{"name": name, "version": strconv.Itoa(version)})
		if err != nil {
			return "", fmt.Errorf("encode the file's name: %w", err)
		}

		content, err := b.Client.agent(
			ctx, b.credentials(), http.MethodGet, "/agent-api/documents/"+url.PathEscape(id)+"/file", asked,
		)
		if err != nil {
			return "", err
		}

		local := filepath.FromSlash(name)
		if err = root.MkdirAll(filepath.Dir(local), 0o700); err == nil {
			err = root.WriteFile(local, content, 0o600)
		}

		if err != nil {
			return "", fmt.Errorf("save the document's files: %w", err)
		}
	}

	return save(folder, title+".md", []byte(markdown))
}
