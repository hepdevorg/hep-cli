package publish

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/bytedance/sonic"
)

// PublishSource is what Publish zips: exactly one of Dir, a folder whose
// index.html or index.md is the entry, or File, a single .html or .md file
// published as index.html or index.md.
//
// A folder's .git directories and .DS_Store files are left out; every other
// regular file, dotfiles included, is zipped. Symlinks and other irregular
// files are skipped.
type PublishSource struct {
	Dir  string
	File string
}

// Metadata describes a Revision. ExpectedRevision, when not nil, guards the
// Publish: 0 only creates, N must be the Current Revision.
//
// Access (AccessPublic, AccessWorkspace or AccessRestricted) is required on
// the Publish that creates the Document, with Viewers (emails of current
// Members) exactly for AccessRestricted, and refused on every later Publish
// (access_on_existing_document): change it with SetDocumentAccess.
type Metadata struct {
	Title            string   `json:"title"`
	Description      string   `json:"description"`
	Tags             []string `json:"tags"`
	ExpectedRevision *int     `json:"expected_revision,omitempty"`
	Access           string   `json:"access,omitempty"`
	Viewers          []string `json:"viewers,omitempty"`
}

// Publish zips source and publishes it as the next Revision of slug,
// streaming the body without buffering the zip.
func (c *Client) Publish(ctx context.Context, slug string, source PublishSource, meta Metadata) (Entry, error) {
	if err := source.check(); err != nil {
		return Entry{}, err
	}

	if meta.Tags == nil {
		meta.Tags = []string{}
	}

	rawMeta, err := sonic.ConfigStd.Marshal(meta)
	if err != nil {
		return Entry{}, err
	}

	pr, pw := io.Pipe()
	m := multipart.NewWriter(pw)

	go func() {
		pw.CloseWithError(writeParts(m, rawMeta, source))
	}()

	response, err := c.send(ctx, http.MethodPost, documentPath(slug)+"/revisions", pr, m.FormDataContentType())
	// Unblocks the writer if the request ended before reading the body.
	pr.CloseWithError(errors.New("hepf: publish request ended")) //nolint:gosec // always nil

	if err != nil {
		return Entry{}, err
	}

	var v Entry

	return v, decode(response, &v)
}

func writeParts(m *multipart.Writer, meta []byte, source PublishSource) error {
	w, err := m.CreateFormField("metadata")
	if err == nil {
		_, err = w.Write(meta)
	}

	if err == nil {
		w, err = m.CreateFormFile("bundle", "bundle.zip")
	}

	if err == nil {
		err = writeZip(w, source)
	}

	if err != nil {
		return err
	}

	return m.Close()
}

func (s PublishSource) check() error {
	switch {
	case (s.Dir == "") == (s.File == ""):
		return errors.New("hepf: publish exactly one of a folder or a file")
	case s.File != "" && entryOf(s.File) == "":
		return errors.New("hepf: a single file must be .html or .md")
	}

	return nil
}

// entryOf is the bundle entry a single file becomes, or "" if none.
func entryOf(file string) string {
	switch strings.ToLower(filepath.Ext(file)) {
	case ".html":
		return "index.html"
	case ".md":
		return "index.md"
	}

	return ""
}

// writeZip zips source into w.
func writeZip(w io.Writer, source PublishSource) error {
	z := zip.NewWriter(w)

	var err error
	if source.File != "" {
		err = addFile(z, source.File, entryOf(source.File))
	} else {
		err = filepath.WalkDir(source.Dir, func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && d.Name() == ".git":
				return filepath.SkipDir
			case !d.Type().IsRegular() || d.Name() == ".DS_Store":
				return nil
			}

			name, err := filepath.Rel(source.Dir, path)
			if err != nil {
				return err
			}

			return addFile(z, path, filepath.ToSlash(name))
		})
	}

	if err != nil {
		return err
	}

	return z.Close()
}

func addFile(z *zip.Writer, path, name string) error {
	f, err := os.Open(path) //nolint:gosec // the caller chose what to publish
	if err != nil {
		return err
	}

	w, err := z.Create(name)
	if err == nil {
		_, err = io.Copy(w, f)
	}

	return errors.Join(err, f.Close())
}
