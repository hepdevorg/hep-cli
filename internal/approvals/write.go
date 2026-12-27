package approvals

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/capture"
	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"
)

// Mockup limits: a mockup is a small static bundle, not a site; its files'
// paths are served under "mockups/<side>/[<option>/]<name>/".
const (
	maxMockupFiles = 2000
	maxMockupBytes = 64 << 20
	maxServedPath  = 1024
)

// BundleWriter writes a new capture bundle in a private staging directory
// next to its destination (artifacts under artifacts/sha256/<hex>, then
// manifest.json, through an os.Root), and publishes it whole under the
// destination name, which must not exist.
type BundleWriter struct {
	root  *os.Root
	dir   string
	stage string
}

// NewBundleWriter stages a bundle for dir, which must not exist (its
// parents may).
func NewBundleWriter(dir string) (*BundleWriter, error) {
	if _, err := os.Lstat(dir); err == nil {
		return nil, bundleError("the bundle directory already exists; pass a new --out")
	}

	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, ioError("cannot create the bundle directory's parent", err)
	}

	// The parent is resolved once: the stage and the bundle live at this
	// real path, which is what git reports (and hep excludes) for them.
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return nil, ioError("cannot resolve the bundle directory's parent", err)
	}

	dir = filepath.Join(parent, filepath.Base(dir))

	stage, err := os.MkdirTemp(parent, ".hep-capture-")
	if err != nil {
		return nil, ioError("cannot create the bundle directory", err)
	}

	w := &BundleWriter{dir: dir, stage: stage}

	if w.root, err = os.OpenRoot(stage); err != nil {
		return nil, errors.Join(ioError("cannot open the bundle directory", err), os.Remove(stage))
	}

	if err = w.root.MkdirAll(path.Dir(manifest.BundleArtifactPath(strings.Repeat("0", 64))), 0o700); err != nil {
		return nil, errors.Join(ioError("cannot create artifacts/sha256", err), w.Discard())
	}

	return w, nil
}

// ioError is an I/O failure without the path it names: errors never echo an
// argument (ADR 0001).
func ioError(what string, err error) error {
	if pathError, ok := errors.AsType[*fs.PathError](err); ok {
		err = pathError.Err
	}

	return fmt.Errorf("%s: %w", what, err)
}

// Stage is the private directory the bundle is written in until published.
func (w *BundleWriter) Stage() string { return w.stage }

// Dir is the bundle's destination, under its parent's real path.
func (w *BundleWriter) Dir() string { return w.dir }

// Close releases the directory.
func (w *BundleWriter) Close() error { return w.root.Close() }

// Discard removes the staged bundle: only what this writer wrote.
func (w *BundleWriter) Discard() error {
	return errors.Join(w.root.Close(), os.RemoveAll(w.stage))
}

// Publish gives the staged bundle its destination name, refusing to
// replace anything another writer put there meanwhile.
func (w *BundleWriter) Publish() error {
	err := renameNoReplace(w.stage, w.dir)
	if errors.Is(err, fs.ErrExist) {
		return bundleError("the bundle directory appeared during the capture; pass a new --out")
	}

	if err != nil {
		return ioError("cannot publish the bundle", err)
	}

	return nil
}

// servable reports whether the viewer serves p (the api's rule): at most
// maxServedPath bytes of segments of letters, digits, '.', '_' and '-',
// none empty or starting with '.'.
func servable(p string) bool {
	if p == "" || len(p) > maxServedPath {
		return false
	}

	for segment := range strings.SplitSeq(p, "/") {
		if segment == "" || segment[0] == '.' {
			return false
		}

		for i := range len(segment) {
			c := segment[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' &&
				c != '-' {
				return false
			}
		}
	}

	return true
}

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

// PutMockup stores the static mockup in dir as one mockup of side under the
// api's rules: regular files only (no links), each of a lowercase allowlisted
// extension within its media type's size cap, at a path the viewer can serve,
// and index.html as the entry and only HTML file. The entry gets hep's helper
// (capture.MockupHelper), so a person can point at the mockup in the review.
func (w *BundleWriter) PutMockup(dir, side, screenID, optionID string) (mockup manifest.Mockup, err error) {
	mockup = manifest.Mockup{Side: side, ScreenID: screenID, OptionID: optionID, Name: side, Entry: "index.html"}
	prefix := mockup.ViewPrefix()

	source := "--mockup-" + side
	if optionID != "" {
		source = "option " + optionID + " (mockup_after)"
	}

	if screenID != "" {
		source += " of screen " + screenID
	}

	src, err := os.OpenRoot(dir)
	if err != nil {
		return mockup, bundleError("cannot open the directory for %s", source)
	}

	defer func() { err = errors.Join(err, src.Close()) }()

	var total int64

	err = fs.WalkDir(src.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// A helper an earlier capture left in the directory is replaced.
		if entry.IsDir() || name == capture.MockupHelperFile {
			return nil
		}

		media, allowed := manifest.MockupMediaType(path.Ext(name))

		switch {
		case !entry.Type().IsRegular():
			return bundleError("%s holds %s, which is not a regular file", source, name)
		case !allowed:
			return bundleError("%s holds %s, whose extension a mockup cannot hold (lowercase %s)", source,
				name, "html, js, mjs, css, woff2, png, webp, jpg, svg or json")
		case media == "text/html" && name != mockup.Entry:
			return bundleError("%s holds %s: a mockup's only HTML file is index.html", source, name)
		case !servable(prefix + name):
			return bundleError("%s holds %s, a path the viewer cannot serve: use letters, digits, '.', '_' "+
				"and '-', no segment starting with '.'", source, name)
		case len(mockup.Files) == maxMockupFiles:
			return bundleError("%s holds more than %d files", source, maxMockupFiles)
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		total += info.Size()
		limit := manifest.MockupMediaMaxBytes(media)

		switch {
		case info.Size() > limit:
			return bundleError("%s holds %s, larger than %d MiB", source, name, limit>>20)
		case total > maxMockupBytes:
			return bundleError("%s is larger than %d MiB", source, maxMockupBytes>>20)
		}

		file, err := src.Open(name)
		if err != nil {
			return err
		}

		body := io.MultiReader(io.LimitReader(file, limit))

		// The api accepts a PNG only with a valid signature and dimensions.
		if media == captureMedia {
			prelude := make([]byte, pngPrelude)
			n, _ := io.ReadFull(body, prelude) //nolint:errcheck // a short file fails PNGSize.

			if _, _, ok := PNGSize(prelude[:n]); !ok {
				return errors.Join(bundleError("%s holds %s, which is not a PNG of valid dimensions", source,
					name), file.Close())
			}

			body = io.MultiReader(bytes.NewReader(prelude[:n]), body)
		}

		if name == mockup.Entry {
			page, err := io.ReadAll(body)
			if err != nil {
				return errors.Join(err, file.Close())
			}

			body = bytes.NewReader(withHelper(page))
		}

		ref, err := w.put(body)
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

		return mockup, bundleError("cannot read %s: %v", source, err)
	}

	for _, file := range mockup.Files {
		if file.Path == mockup.Entry {
			ref, err := w.Put(capture.MockupHelper)
			mockup.Files = append(mockup.Files, manifest.MockupFile{Path: capture.MockupHelperFile, Artifact: ref})

			return mockup, err
		}
	}

	return mockup, bundleError("%s has no index.html", source)
}

// headStart is where a page's own scripts can first be: after its head tag,
// or after the doctype of a page that leaves the tag out.
var headStart = regexp.MustCompile(`(?i)<head(?:\s[^>]*)?>|<!doctype[^>]*>`)

// withHelper is the HTML page with the helper's script before every other.
func withHelper(page []byte) []byte {
	const tag = `<script src="` + capture.MockupHelperFile + `"></script>`

	if bytes.Contains(page, []byte(tag)) {
		return page
	}

	at := 0

	for _, match := range headStart.FindAllIndex(page, 2) {
		at = match[1]

		if page[match[0]+1] != '!' {
			break
		}
	}

	return slices.Concat(page[:at], []byte(tag), page[at:])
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

	// propose refuses a bundle whose artifacts need two media types.
	if _, err = b.Media(); err != nil {
		return nil, err
	}

	if err = w.root.WriteFile(manifest.BundleManifest, raw, 0o600); err != nil {
		return nil, err
	}

	return b, nil
}

// CoveredTrees is each covered path's git object at commit: a directory's
// tree or a regular file's blob, as the gate compares them; anything else
// is refused.
func CoveredTrees(ctx context.Context, git Git, commit string, paths []string) ([]manifest.Covered, error) {
	covered := make([]manifest.Covered, 0, len(paths))

	for _, p := range paths {
		entry, err := entryAt(ctx, git, commit, p)
		if err != nil {
			return nil, err
		}

		mode, tree, _ := strings.Cut(entry, " ")
		if (mode != "040000" && mode != "100644" && mode != "100755") || !manifest.IsGitObject(tree) {
			return nil, fmt.Errorf("%w: --covered %s is not a directory or a regular file at HEAD", ErrCapture, p)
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
	args := append([]string{
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none", "--",
	}, paths...)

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

// pngPrelude is a PNG's signature and IHDR chunk up to its dimensions;
// maxDimension is the api's bound on each.
const (
	pngPrelude   = 24
	maxDimension = 16384
)

// PNGSize reads a PNG's width and height from its first bytes, as the api
// does before it stores one.
func PNGSize(b []byte) (width, height int, ok bool) {
	if len(b) < pngPrelude || string(b[:8]) != "\x89PNG\r\n\x1a\n" || binary.BigEndian.Uint32(b[8:12]) != 13 ||
		string(b[12:16]) != "IHDR" {
		return 0, 0, false
	}

	w, h := binary.BigEndian.Uint32(b[16:20]), binary.BigEndian.Uint32(b[20:24])
	if w == 0 || h == 0 || w > maxDimension || h > maxDimension {
		return 0, 0, false
	}

	return int(w), int(h), true
}
