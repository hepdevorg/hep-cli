package approvals

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/hepdevorg/hepos-approvals/client/manifest"
)

// Mockup limits: a mockup is a small static bundle, not a site.
const (
	maxMockupFiles = 2000
	maxMockupBytes = 64 << 20
)

// BundleWriter writes a new capture bundle: artifacts under
// artifacts/sha256/<hex>, then manifest.json, through an os.Root of a
// directory that was empty.
type BundleWriter struct {
	root *os.Root
}

// NewBundleWriter creates dir (and its parents), which must not exist or be
// empty.
func NewBundleWriter(dir string) (*BundleWriter, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, bundleError("cannot create the bundle directory: %v", errors.Unwrap(err))
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, bundleError("cannot read the bundle directory")
	}

	if len(entries) > 0 {
		return nil, bundleError("the bundle directory is not empty; pass another --out")
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, bundleError("cannot open the bundle directory")
	}

	if err = root.MkdirAll(path.Dir(manifest.BundleArtifactPath(strings.Repeat("0", 64))), 0o700); err != nil {
		return nil, errors.Join(bundleError("cannot create artifacts/sha256"), root.Close())
	}

	return &BundleWriter{root: root}, nil
}

// Close releases the directory.
func (w *BundleWriter) Close() error { return w.root.Close() }

// Put stores body as an artifact and returns its reference.
func (w *BundleWriter) Put(body []byte) (string, error) {
	return w.put(bytes.NewReader(body))
}

// put streams r into a temporary file, then names it by its SHA-256.
func (w *BundleWriter) put(r io.Reader) (string, error) {
	var nonce [8]byte

	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}

	temp := "artifacts/.put-" + hex.EncodeToString(nonce[:])

	file, err := w.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}

	digest := sha256.New()
	_, err = io.Copy(io.MultiWriter(file, digest), r)

	if err = errors.Join(err, file.Close()); err != nil {
		return "", errors.Join(err, w.root.Remove(temp))
	}

	sum := hex.EncodeToString(digest.Sum(nil))
	if err = w.root.Rename(temp, manifest.BundleArtifactPath(sum)); err != nil {
		return "", errors.Join(err, w.root.Remove(temp))
	}

	return manifest.ArtifactPrefix + sum, nil
}

// PutMockup stores the static mockup in dir as one mockup of side: every
// regular file (no links, only the media types the api accepts), with
// index.html as its entry.
func (w *BundleWriter) PutMockup(dir, side string) (mockup manifest.Mockup, err error) {
	mockup = manifest.Mockup{Side: side, Name: side, Entry: "index.html"}

	src, err := os.OpenRoot(dir)
	if err != nil {
		return mockup, bundleError("cannot open the --mockup-%s directory", side)
	}

	defer func() { err = errors.Join(err, src.Close()) }()

	var total int64

	err = fs.WalkDir(src.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir():
			return nil
		case !entry.Type().IsRegular():
			return bundleError("--mockup-%s holds %s, which is not a regular file", side, name)
		case mockupMedia[strings.ToLower(path.Ext(name))] == "":
			return bundleError("--mockup-%s holds %s, whose type a mockup cannot hold", side, name)
		case len(mockup.Files) == maxMockupFiles:
			return bundleError("--mockup-%s holds more than %d files", side, maxMockupFiles)
		}

		file, err := src.Open(name)
		if err != nil {
			return err
		}

		info, err := file.Stat()
		if err == nil {
			total += info.Size()
		}

		if err == nil && total > maxMockupBytes {
			err = bundleError("--mockup-%s is larger than %d MiB", side, maxMockupBytes>>20)
		}

		var ref string
		if err == nil {
			ref, err = w.put(io.LimitReader(file, maxMockupBytes))
		}

		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}

		mockup.Files = append(mockup.Files, manifest.MockupFile{Path: name, Artifact: ref})

		return nil
	})
	if err != nil {
		if errors.Is(err, ErrBundle) {
			return mockup, err
		}

		return mockup, bundleError("cannot read --mockup-%s: %v", side, err)
	}

	for _, file := range mockup.Files {
		if file.Path == mockup.Entry {
			return mockup, nil
		}
	}

	return mockup, bundleError("--mockup-%s has no index.html", side)
}

// Finish writes m as manifest.json and returns the bundle as hep reads it
// (so the revision printed is the one propose submits).
func (w *BundleWriter) Finish(m *manifest.Manifest) (*Bundle, error) {
	raw, err := sonic.ConfigStd.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}

	raw = append(raw, '\n')

	b := &Bundle{root: w.root}
	if err = b.set(raw); err != nil {
		return nil, err
	}

	if err = w.root.WriteFile(manifest.BundleManifest, raw, 0o600); err != nil {
		return nil, err
	}

	return b, nil
}

// CoveredTrees is each covered path's tree at commit; a path that is not a
// directory there is refused.
func CoveredTrees(ctx context.Context, git Git, commit string, paths []string) ([]manifest.Covered, error) {
	covered := make([]manifest.Covered, 0, len(paths))

	for _, p := range paths {
		entry, err := entryAt(ctx, git, commit, p)
		if err != nil {
			return nil, err
		}

		mode, tree, _ := strings.Cut(entry, " ")
		if mode != "040000" || !manifest.IsGitObject(tree) {
			return nil, fmt.Errorf("%w: --covered %s is not a directory at HEAD", ErrCapture, p)
		}

		covered = append(covered, manifest.Covered{Path: p, Tree: tree})
	}

	return covered, nil
}

// ErrCapture marks a working tree a capture refuses.
var ErrCapture = errors.New("capture")

// maxDirty bounds the changed paths a refusal names.
const maxDirty = 20

// Dirty names the changed, staged and untracked (not ignored) files under
// paths, so a capture renders only committed content.
func Dirty(ctx context.Context, git Git, paths []string) ([]string, error) {
	args := append([]string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--"}, paths...)

	out, err := git(ctx, args...)
	if err != nil {
		if _, failed := errors.AsType[*exec.ExitError](err); failed {
			return nil, errors.New("git status failed in this repository")
		}

		return nil, err
	}

	var dirty []string

	records := bytes.Split(out, []byte{0})
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 {
			continue
		}

		dirty = append(dirty, string(record[3:]))

		// A rename or copy is followed by its source path.
		if record[0] == 'R' || record[0] == 'C' {
			i++
		}
	}

	return dirty, nil
}

// DirtyError is the refusal of a working tree with the paths changed.
func DirtyError(dirty []string) error {
	named := dirty[:min(len(dirty), maxDirty)]
	more := ""

	if len(dirty) > maxDirty {
		more = fmt.Sprintf(" and %d more", len(dirty)-maxDirty)
	}

	return fmt.Errorf("%w: commit or stash the changes under the covered paths first (%s%s)", ErrCapture,
		strings.Join(named, ", "), more)
}
