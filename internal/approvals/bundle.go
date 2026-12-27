// Package approvals supplies the CLI's local capture bundles and checks of
// covered paths against the local Git tree. The wire client and manifest
// rules come from the Approvals module; its origins are the hepos profile's
// (gateway.Profile).
package approvals

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"

	"github.com/hepdevorg/hep-cli/internal/capture"
)

const (
	// captureMedia is every capture's media type.
	captureMedia = "image/png"
	// diffMedia is the diff summary's media type.
	diffMedia = "text/x-diff"
	// partsMedia is the media type of what is where on a capture.
	partsMedia = "application/json"
)

// ErrBundle marks a local bundle hep cannot submit as it is.
var ErrBundle = errors.New("bundle")

func bundleError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBundle, fmt.Sprintf(format, args...))
}

// Bundle is a local capture bundle: manifest.json and the artifacts under
// artifacts/sha256/<hex>, read through an os.Root so no path in it leads
// outside the directory.
type Bundle struct {
	root *os.Root
	// Manifest is the parsed document, Raw its bytes as submitted and
	// Revision the SHA-256 of their canonical form.
	Manifest *manifest.Manifest
	Raw      []byte
	Revision string
}

// OpenBundle reads and checks the bundle in dir.
func OpenBundle(dir string) (*Bundle, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		// The path is not repeated: errors never echo an argument.
		return nil, bundleError("cannot open the bundle directory")
	}

	b := &Bundle{root: root}
	if err = b.read(); err != nil {
		return nil, errors.Join(err, root.Close())
	}

	return b, nil
}

func (b *Bundle) read() error {
	file, err := b.root.Open(manifest.BundleManifest)
	if errors.Is(err, fs.ErrNotExist) {
		return bundleError("no %s in the bundle; run `hep approvals capture` first", manifest.BundleManifest)
	}

	if err != nil {
		return bundleError("cannot read %s: %v", manifest.BundleManifest, err)
	}

	raw, err := io.ReadAll(io.LimitReader(file, manifest.MaxSize+1))
	if err = errors.Join(err, file.Close()); err != nil {
		return bundleError("cannot read %s: %v", manifest.BundleManifest, err)
	}

	return b.set(raw)
}

// set adopts raw as the manifest document.
func (b *Bundle) set(raw []byte) error {
	m, err := manifest.Parse(raw)
	if err != nil {
		return bundleError("%s: %v", manifest.BundleManifest, err)
	}

	if len(m.Options) > 0 || len(m.Screens) > 0 {
		if err := checkOptionCaptures(m); err != nil {
			return err
		}
	}

	_, revision, err := manifest.Canonical(raw)
	if err != nil {
		return bundleError("%s: %v", manifest.BundleManifest, err)
	}

	b.Manifest, b.Raw, b.Revision = m, raw, revision

	return nil
}

// Parse already enforces unique capture slots and declared option IDs. With
// every slot in the studio's matrix, the count proves no preview is missing.
func checkOptionCaptures(m *manifest.Manifest) error {
	sides := 1 + len(m.Options)
	if len(m.Screens) > 0 {
		sides = 0
		for _, s := range m.Screens {
			sides += 1 + max(1, len(s.Options))
		}
	}

	want := sides * len(capture.Viewports) * len(capture.Themes)
	if len(m.Captures) != want {
		return bundleError(
			"expected %d captures covering before and every after design of each screen; capture again",
			want,
		)
	}

	for i, c := range m.Captures {
		viewport := capture.Viewport{Name: c.Viewport, Width: c.Width, Height: c.Height}
		if !slices.Contains(capture.Viewports, viewport) || !slices.Contains(capture.Themes, c.Theme) {
			return bundleError("captures[%d] has an unsupported viewport, size or theme; capture again", i)
		}
	}

	return nil
}

// Close releases the bundle directory.
func (b *Bundle) Close() error { return b.root.Close() }

// SetPolicy binds the manifest to policy (a lowercase UUID). The policy is
// part of the manifest, so binding one makes a new revision: the bundle's
// manifest.json is rewritten (atomically, keeping its mode) so the bundle
// stays the evidence of the revision submitted. A manifest that already
// names another policy is refused.
func (b *Bundle) SetPolicy(policy string) error {
	switch b.Manifest.PolicyID {
	case policy:
		return nil
	case "":
	default:
		return bundleError("the manifest already names policy %s; capture again to change it", b.Manifest.PolicyID)
	}

	next := *b.Manifest
	next.PolicyID = policy

	raw, err := sonic.ConfigStd.MarshalIndent(&next, "", "  ")
	if err != nil {
		return err
	}

	raw = append(raw, '\n')

	previous := b.Raw

	if err = b.set(raw); err != nil {
		return err
	}

	return b.replaceManifest(previous, raw)
}

// rebindLock is held (created O_EXCL) while one hep compares and publishes
// a rewritten manifest.json, so two binds of one bundle cannot both pass.
const rebindLock = "." + manifest.BundleManifest + ".hep-lock"

// replaceManifest swaps manifest.json for raw through a temporary file only
// this writer created (O_EXCL), and only while manifest.json still holds
// previous, under rebindLock: a bundle another hep rebinds or rebound
// meanwhile is left alone.
func (b *Bundle) replaceManifest(previous, raw []byte) error {
	info, err := b.root.Stat(manifest.BundleManifest)
	if err != nil {
		return err
	}

	var nonce [8]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return err
	}

	temp := "." + manifest.BundleManifest + "." + hex.EncodeToString(nonce[:]) + ".hep-tmp"

	file, err := b.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("rewrite %s: %w", manifest.BundleManifest, err)
	}

	_, err = file.Write(raw)
	if err = errors.Join(err, file.Sync(), file.Close()); err == nil {
		if err = b.root.Chmod(temp, info.Mode().Perm()); err == nil {
			err = b.publish(previous, temp)
		}
	}

	if err != nil {
		return fmt.Errorf("rewrite %s: %w", manifest.BundleManifest, errors.Join(err, b.root.Remove(temp)))
	}

	return nil
}

// publish compares and renames under rebindLock.
func (b *Bundle) publish(previous []byte, temp string) error {
	lock, err := b.root.OpenFile(rebindLock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return bundleError("another hep is rebinding this bundle (or one stopped midway: remove %s)", rebindLock)
	}

	if err != nil {
		return err
	}

	if err = errors.Join(lock.Close(), b.unchanged(previous)); err == nil {
		err = b.root.Rename(temp, manifest.BundleManifest)
	}

	return errors.Join(err, b.root.Remove(rebindLock))
}

// unchanged refuses a manifest.json that no longer holds previous.
func (b *Bundle) unchanged(previous []byte) error {
	current, err := b.root.ReadFile(manifest.BundleManifest)
	if err != nil {
		return err
	}

	if !bytes.Equal(current, previous) {
		return bundleError("%s changed while hep rebound it; run propose again", manifest.BundleManifest)
	}

	return nil
}

// Media maps each artifact's hex SHA-256 to the media type it is uploaded
// as: PNG for captures, JSON for their parts, the extension's type for mockup files, a diff for
// the diff summary.
func (b *Bundle) Media() (map[string]string, error) {
	media := make(map[string]string, len(b.Manifest.Captures)+1)

	add := func(ref, kind string) error {
		sum := ref[len(manifest.ArtifactPrefix):]
		if have, ok := media[sum]; ok && have != kind {
			return bundleError("artifact %s is used both as %s and as %s; the api stores one media type per artifact",
				sum, have, kind)
		}

		media[sum] = kind

		return nil
	}

	for _, c := range b.Manifest.Captures {
		if err := add(c.Artifact, captureMedia); err != nil {
			return nil, err
		}

		if c.Parts == "" {
			continue
		}

		if err := add(c.Parts, partsMedia); err != nil {
			return nil, err
		}
	}

	for _, mockup := range b.Manifest.Mockups {
		for _, f := range mockup.Files {
			kind, ok := manifest.MockupMediaType(path.Ext(f.Path))
			if !ok {
				return nil, bundleError("mockup file %s/%s has an extension outside the allowlist", mockup.Name, f.Path)
			}

			if err := add(f.Artifact, kind); err != nil {
				return nil, err
			}
		}
	}

	if b.Manifest.Diff != nil {
		if err := add(b.Manifest.Diff.Artifact, diffMedia); err != nil {
			return nil, err
		}
	}

	return media, nil
}

// Artifact opens the artifact with the hex SHA-256 sum, checked against its
// address, positioned at its start; the caller closes it.
func (b *Bundle) Artifact(sum string) (*os.File, int64, error) {
	if !manifest.IsSHA256(sum) {
		return nil, 0, bundleError("the api asked for an artifact that is not a SHA-256")
	}

	name := manifest.BundleArtifactPath(sum)

	file, err := b.root.Open(name)
	if err != nil {
		return nil, 0, bundleError("artifact %s is not in the bundle (%s)", sum, name)
	}

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, 0, errors.Join(bundleError("artifact %s is not a regular file", sum), file.Close())
	}

	hash := sha256.New()
	if _, err = io.Copy(hash, file); err != nil {
		return nil, 0, errors.Join(bundleError("cannot read artifact %s: %v", sum, err), file.Close())
	}

	if hex.EncodeToString(hash.Sum(nil)) != sum {
		return nil, 0, errors.Join(bundleError("artifact %s does not hash to its address; capture again", sum),
			file.Close())
	}

	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return nil, 0, errors.Join(err, file.Close())
	}

	return file, info.Size(), nil
}
