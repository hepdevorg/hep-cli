package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/history/embed"
)

// Model is the embedding model's files and where they come from: one revision,
// each file with its size and SHA-256.
type Model struct {
	Name     string
	Revision string
	// Origin is the address the files' names are appended to.
	Origin string
	Shape  embed.Shape
	// Weights and Vocabulary are its files.
	Weights, Vocabulary File
	// Stall is how long a download may send nothing; 0 is stalled.
	Stall time.Duration
}

// stalled is how long hep waits for a silent server.
const stalled = 30 * time.Second

var errStalled = errors.New("the server stopped sending")

// File is a file to download.
type File struct {
	Name   string
	SHA256 string
	Size   int64
}

// BGESmall is BAAI/bge-small-en-v1.5 (MIT license), pinned.
func BGESmall() *Model {
	const revision = "5c38ec7c405ec4b44b94cc5a9bb96e735b38267a"

	return &Model{
		Name: "BAAI/bge-small-en-v1.5", Revision: revision,
		Origin: "https://huggingface.co/BAAI/bge-small-en-v1.5/resolve/" + revision + "/",
		Shape:  embed.BGESmall(),
		Weights: File{
			Name: "model.safetensors", Size: 133466304,
			SHA256: "3c9f31665447c8911517620762200d2245a2518d6e7208acc78cd9db317e21ad",
		},
		Vocabulary: File{
			Name: "vocab.txt", Size: 231508,
			SHA256: "07eced375cec144d27c900241f3e339478dec958f92fddbc551f295c992038a3",
		},
	}
}

// Size is the download's size in bytes.
func (m *Model) Size() int64 { return m.Weights.Size + m.Vocabulary.Size }

func (m *Model) files() []File { return []File{m.Vocabulary, m.Weights} }

const modelDirectory = "model"

// ErrModelChanged is a model file that is not the one hep downloaded.
var ErrModelChanged = exit.New(exit.Blocked,
	"the model that hep history searches with is missing or was changed; download it again with `hep history setup`")

// identity is a file as it was when its SHA-256 was checked. A later change,
// also one of the same size, moves its change time, which programs can't set.
func identity(info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}

	return fmt.Sprintf("%d %d %d %d", info.Size(), info.ModTime().UnixNano(), changeTime(stat), stat.Ino)
}

// Download gets the model's files that are not there yet over client and
// checks each. It is the only thing in this package that uses the network.
func (s *Store) Download(ctx context.Context, client *http.Client, model *Model, report func(done, all int64)) error {
	dir := filepath.Join(s.dir, modelDirectory)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	var before int64

	for _, file := range model.files() {
		if err := s.checkFile(file); err != nil {
			if !errors.Is(err, ErrModelChanged) {
				return err
			}

			err = download(
				ctx,
				client,
				model.Origin+file.Name,
				filepath.Join(dir, file.Name),
				file,
				model.Stall,
				func(done int64) {
					report(before+done, model.Size())
				},
			)
			if err != nil {
				return err
			}

			if err = s.checkFile(file); err != nil {
				return err
			}
		}

		before += file.Size
	}

	return nil
}

func download(
	ctx context.Context, client *http.Client, address, path string, file File, patience time.Duration,
	report func(done int64),
) (err error) {
	if patience == 0 {
		patience = stalled
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	silence := time.AfterFunc(patience, func() { cancel(errStalled) })
	defer silence.Stop()

	defer func() {
		// The address in Go's error says nothing to a person, and a silent
		// server shows as a cancellation.
		if failed, ok := errors.AsType[*url.Error](err); ok {
			err = failed.Err
		}

		if err != nil && errors.Is(context.Cause(ctx), errStalled) {
			err = errStalled
		}
	}()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return err
	}

	response, err := client.Do(request)
	if err != nil {
		return err
	}

	defer func() { err = errors.Join(err, response.Body.Close()) }()

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", request.URL.Host, response.StatusCode)
	}

	temporary, err := os.CreateTemp(filepath.Dir(path), "."+file.Name+"-*")
	if err != nil {
		return err
	}

	defer func() {
		if e := os.Remove(temporary.Name()); e != nil && !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}()

	body := &counted{from: io.LimitReader(response.Body, file.Size+1), sum: sha256.New(), report: func(done int64) {
		silence.Reset(patience)
		report(done)
	}}

	_, err = io.Copy(temporary, body)
	if err = errors.Join(err, temporary.Sync(), temporary.Close()); err != nil {
		return err
	}

	if body.size != file.Size || hex.EncodeToString(body.sum.Sum(nil)) != file.SHA256 {
		return errors.New("what came is not the one hep expects (its size or SHA-256 differs)")
	}

	return os.Rename(temporary.Name(), path)
}

// counted hashes and counts what is read through it.
type counted struct {
	from   io.Reader
	sum    hash.Hash
	size   int64
	report func(done int64)
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.from.Read(p)
	c.sum.Write(p[:n])
	c.size += int64(n)
	c.report(c.size)

	return n, err
}

// checkFile holds a model file to its size and SHA-256. The hash is computed
// again only when the file is not as it was at the last check.
func (s *Store) checkFile(file File) (err error) {
	path := filepath.Join(s.dir, modelDirectory, file.Name)

	opened, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // G304: hep's own model file.
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return ErrModelChanged
		}

		return err
	}

	defer func() { err = errors.Join(err, opened.Close()) }()

	info, err := opened.Stat()
	if err != nil {
		return err
	}

	if info.Size() != file.Size {
		return ErrModelChanged
	}

	now := identity(info)

	checked, err := s.Setting("checked " + file.Name)
	if err != nil || checked == now && now != "" {
		return err
	}

	sum := sha256.New()
	if _, err = io.Copy(sum, opened); err != nil {
		return err
	}

	if hex.EncodeToString(sum.Sum(nil)) != file.SHA256 {
		return ErrModelChanged
	}

	return s.Set("checked "+file.Name, now)
}

// Loaded is the model that was checked, open.
type Loaded struct {
	*embed.Model

	// weights is the mapped file as it was when it was checked.
	weights string
}

// Unchanged is ErrModelChanged once the file the vectors are computed from is no
// longer as it was checked. A vector computed before that call is the model's.
func (l *Loaded) Unchanged() error {
	info, err := l.File()
	if err != nil {
		return err
	}

	if identity(info) != l.weights {
		return ErrModelChanged
	}

	return nil
}

// Vector computes the vector of one text.
func (l *Loaded) Vector(text string) ([]float32, error) {
	vector := make([]float32, l.Shape().Dim)
	if err := l.NewEncoder().Embed(vector, text); err != nil {
		return nil, changed(err)
	}

	return vector, l.Unchanged()
}

// changed is what a damaged model means here: the file was good at setup.
func changed(err error) error {
	if errors.Is(err, embed.ErrModel) {
		return ErrModelChanged
	}

	return err
}

// OpenModel opens the downloaded model.
func (s *Store) OpenModel(model *Model) (*Loaded, error) {
	dir := filepath.Join(s.dir, modelDirectory)

	for _, file := range model.files() {
		if err := s.checkFile(file); err != nil {
			return nil, err
		}
	}

	opened, err := embed.Open(
		filepath.Join(dir, model.Weights.Name),
		filepath.Join(dir, model.Vocabulary.Name),
		model.Shape,
	)
	if err != nil {
		return nil, changed(err)
	}

	loaded := &Loaded{Model: opened}

	// The vocabulary is in memory now, and the file that is mapped is the one
	// that was checked: neither was replaced in between.
	if err = s.checkFile(model.Vocabulary); err == nil {
		loaded.weights, err = s.Setting("checked " + model.Weights.Name)
	}

	if err == nil {
		err = loaded.Unchanged()
	}

	if err != nil {
		return nil, errors.Join(err, loaded.Close())
	}

	return loaded, nil
}
