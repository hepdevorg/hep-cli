// Package registry is what hep needs of hepos Registry: its catalog of
// approved agents and skills, and the pinned tools that install them
// (agnthub and the skills CLI), which hep installs under its data directory.
package registry

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// Pin is a pinned agnthub release: hep downloads the archive for its
// platform from BaseURL and installs it only when the archive's SHA-256 is
// the one compiled in.
type Pin struct {
	// SHA256 is each archive's SHA-256 (hex) by file name.
	SHA256  map[string]string
	Version string
	// BaseURL is the release's download directory.
	BaseURL string
}

// Agnthub is agnthub 0.11.0; the hashes are agnthub-cli@0.11.0's
// checksums.json.
var Agnthub = Pin{
	Version: "0.11.0",
	BaseURL: "https://github.com/agnthub-sh/agnthub/releases/download/v0.11.0",
	SHA256: map[string]string{
		"agnthub_0.11.0_linux_amd64.tar.gz":  "dc1ba98629955223285b8cbf4010b9f813ceba552840af5c4f1643e546d3c65c",
		"agnthub_0.11.0_linux_arm64.tar.gz":  "67bf209413a8fcaa9ace8cde57abaa06dddaf743fe786997db9a106a2d1db74f",
		"agnthub_0.11.0_darwin_amd64.tar.gz": "4c9f37fc79d91ee2c408789c1bb478131823eee9f65ad1530acc00dbd3aae539",
		"agnthub_0.11.0_darwin_arm64.tar.gz": "57fb1608c0d5732293efd1a6d05ee4bedf25c22b43d58cf37fe99f622f83adf3",
		"agnthub_0.11.0_windows_amd64.zip":   "65542becfee54c89bb4e902415fe3916aaa0c7f44fcbbf97c992a396ab221ef8",
		"agnthub_0.11.0_windows_arm64.zip":   "88e0122c298f3fc34c261518b55697622ef21835cca7e694516e700578241eba",
	},
}

// SkillsVersion is the pinned skills CLI, installed by `npm ci` from the
// embedded lockfile, whose integrity hashes are the check.
const SkillsVersion = "1.9.0"

//go:embed skills/package.json skills/package-lock.json
var skillsFiles embed.FS

// maxArchive bounds a downloaded release archive and the binary in it.
const maxArchive = 256 << 20

// releaseHosts are the hosts a release download may be redirected to.
var releaseHosts = map[string]bool{
	"github.com": true, "objects.githubusercontent.com": true, "release-assets.githubusercontent.com": true,
}

// Tools are the pinned tools' executables.
type Tools struct {
	Agnthub string
	// Skills is the skills CLI (a Node.js script).
	Skills string
}

// Toolbox installs the pinned tools under Dir and finds them there.
type Toolbox struct {
	HTTP *http.Client
	// Source is the environment npm runs with (PATH finds npm and node).
	Source config.Source
	// Output receives npm's output.
	Output io.Writer
	Pin    Pin
	// Dir is hep's tools directory, $XDG_DATA_HOME/hep/tools.
	Dir          string
	GOOS, GOARCH string
	UserAgent    string
}

// NewToolbox is the toolbox of source's data directory for this platform.
func NewToolbox(source config.Source, output io.Writer, userAgent string) (*Toolbox, error) {
	data, err := source.DataHome()
	if err != nil {
		return nil, err
	}

	return &Toolbox{
		HTTP: &http.Client{
			Timeout: 5 * time.Minute,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}

				if req.URL.Scheme != "https" || !releaseHosts[req.URL.Hostname()] {
					return errors.New("refusing a redirect to " + req.URL.Host)
				}

				return nil
			},
		},
		Source: source, Output: output, Pin: Agnthub, Dir: filepath.Join(data, "hep", "tools"),
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, UserAgent: userAgent,
	}, nil
}

// Paths are where the tools are once installed.
func (t *Toolbox) Paths() Tools {
	return Tools{
		Agnthub: filepath.Join(t.agnthubDir(), t.agnthubBinary()),
		Skills:  filepath.Join(t.skillsDir(), "node_modules", ".bin", "skills"),
	}
}

// Ensure installs the skills CLI, and agnthub when asked, unless they are
// already installed intact, and returns their paths.
func (t *Toolbox) Ensure(ctx context.Context, agnthub bool) (Tools, error) {
	if agnthub {
		if err := t.ensureAgnthub(ctx); err != nil {
			return Tools{}, err
		}
	}

	if err := t.ensureSkills(ctx); err != nil {
		return Tools{}, err
	}

	return t.Paths(), nil
}

func (t *Toolbox) agnthubDir() string { return filepath.Join(t.Dir, "agnthub", t.Pin.Version) }

func (t *Toolbox) skillsDir() string { return filepath.Join(t.Dir, "skills", SkillsVersion) }

func (t *Toolbox) agnthubBinary() string {
	if t.GOOS == "windows" {
		return "agnthub.exe"
	}

	return "agnthub"
}

func (t *Toolbox) agnthubAsset() string {
	format := "tar.gz"
	if t.GOOS == "windows" {
		format = "zip"
	}

	return fmt.Sprintf("agnthub_%s_%s_%s.%s", t.Pin.Version, t.GOOS, t.GOARCH, format)
}

// recordName is the file next to the binary holding the SHA-256 hep
// computed of it once the archive was verified.
const recordName = "binary.sha256"

// agnthubIntact reports whether dir holds the binary hep recorded.
func (t *Toolbox) agnthubIntact(dir string) bool {
	recorded, err := os.ReadFile(filepath.Join(dir, recordName)) //nolint:gosec // G304: hep's own tools directory.
	if err != nil {
		return false
	}

	actual, err := fileHash(filepath.Join(dir, t.agnthubBinary()))

	return err == nil && actual == strings.TrimSpace(string(recorded))
}

func (t *Toolbox) ensureAgnthub(ctx context.Context) error {
	final := t.agnthubDir()
	if t.agnthubIntact(final) {
		return nil
	}

	asset := t.agnthubAsset()

	want, ok := t.Pin.SHA256[asset]
	if !ok {
		return exit.New(exit.Blocked, "agnthub "+t.Pin.Version+" has no release for "+t.GOOS+"/"+t.GOARCH)
	}

	return install(final, func(dir string) error {
		archive := filepath.Join(dir, asset)

		got, err := t.download(ctx, t.Pin.BaseURL+"/"+asset, archive)
		if err != nil {
			return err
		}

		if got != want {
			return exit.New(exit.Blocked, fmt.Sprintf("refusing agnthub %s: the download's SHA-256 is %s, "+
				"but hep pins %s", asset, got, want))
		}

		binary := filepath.Join(dir, t.agnthubBinary())
		if t.GOOS == "windows" {
			err = extractZip(archive, t.agnthubBinary(), binary)
		} else {
			err = extractTarGz(archive, t.agnthubBinary(), binary)
		}

		if err != nil {
			return fmt.Errorf("agnthub %s: %w", asset, err)
		}

		if err = os.Remove(archive); err != nil {
			return err
		}

		hash, err := fileHash(binary)
		if err != nil {
			return err
		}

		return os.WriteFile(filepath.Join(dir, recordName), []byte(hash+"\n"), 0o644) //nolint:gosec // G306: public.
	}, t.agnthubIntact)
}

// download writes url to file and returns its SHA-256.
func (t *Toolbox) download(ctx context.Context, url, file string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", err
	}

	req.Header.Set("User-Agent", t.UserAgent)

	resp, err := t.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("download agnthub: %w", err)
	}

	defer resp.Body.Close() //nolint:errcheck // a read-only body.

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download agnthub %s: HTTP %d", url, resp.StatusCode)
	}

	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: a temp dir.
	if err != nil {
		return "", err
	}

	hash := sha256.New()

	n, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(resp.Body, maxArchive+1))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}

	switch {
	case err != nil:
		return "", fmt.Errorf("download agnthub: %w", err)
	case n > maxArchive:
		return "", errors.New("download agnthub: the archive is unexpectedly large")
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// extractTarGz writes the regular file name at the archive's root to dst.
func extractTarGz(archive, name, dst string) error {
	file, err := os.Open(archive) //nolint:gosec // G304: the verified download.
	if err != nil {
		return err
	}

	defer file.Close() //nolint:errcheck // read-only.

	unzipped, err := gzip.NewReader(file)
	if err != nil {
		return err
	}

	reader := tar.NewReader(unzipped)

	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("the archive has no " + name)
		}

		if err != nil {
			return err
		}

		if header.Typeflag == tar.TypeReg && path.Clean(header.Name) == name {
			return writeBinary(dst, reader, header.Size)
		}
	}
}

// extractZip writes the regular file name at the archive's root to dst.
func extractZip(archive, name, dst string) error {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}

	defer reader.Close() //nolint:errcheck // read-only.

	for _, entry := range reader.File {
		if path.Clean(entry.Name) != name || !entry.Mode().IsRegular() {
			continue
		}

		body, err := entry.Open()
		if err != nil {
			return err
		}

		size := min(entry.UncompressedSize64, maxArchive+1)
		err = writeBinary(dst, body, int64(size))

		return errors.Join(err, body.Close())
	}

	return errors.New("the archive has no " + name)
}

func writeBinary(dst string, src io.Reader, size int64) error {
	if size > maxArchive {
		return errors.New("the binary is unexpectedly large")
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755) //nolint:gosec // G302,G304: a program.
	if err != nil {
		return err
	}

	_, err = io.Copy(out, io.LimitReader(src, size))

	return errors.Join(err, out.Close())
}

func fileHash(file string) (string, error) {
	in, err := os.Open(file) //nolint:gosec // G304: hep's own tools directory.
	if err != nil {
		return "", err
	}

	defer in.Close() //nolint:errcheck // read-only.

	hash := sha256.New()
	if _, err = io.Copy(hash, in); err != nil {
		return "", err
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// skillsIntact reports whether dir holds the pinned skills CLI: the
// embedded package files and the installed skills package at its version.
func skillsIntact(dir string) bool {
	for _, name := range []string{"package.json", "package-lock.json"} {
		want, err := skillsFiles.ReadFile("skills/" + name)
		if err != nil {
			return false
		}

		got, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // G304: hep's own tools directory.
		if err != nil || !bytes.Equal(got, want) {
			return false
		}
	}

	installed := filepath.Join(dir, "node_modules", "skills", "package.json")

	body, err := os.ReadFile(installed) //nolint:gosec // G304: hep's own tools directory.
	if err != nil {
		return false
	}

	var manifest struct {
		Version string `json:"version"`
	}

	if sonic.Unmarshal(body, &manifest) != nil || manifest.Version != SkillsVersion {
		return false
	}

	info, err := os.Stat(filepath.Join(dir, "node_modules", ".bin", "skills"))

	return err == nil && info.Mode().IsRegular()
}

func (t *Toolbox) ensureSkills(ctx context.Context) error {
	// The skills CLI runs on node; npm installs it.
	_, hasNode := gateway.LookPath(t.Source, "node")
	npm, hasNPM := gateway.LookPath(t.Source, "npm")

	if !hasNode || !hasNPM {
		return exit.New(exit.Blocked, "the skills CLI needs Node.js 18 or later: put node and npm on PATH and re-run")
	}

	final := t.skillsDir()
	if skillsIntact(final) {
		return nil
	}

	return install(final, func(dir string) error {
		for _, name := range []string{"package.json", "package-lock.json"} {
			body, err := skillsFiles.ReadFile("skills/" + name)
			if err != nil {
				return err
			}

			if err = os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil { //nolint:gosec // G306: public.
				return err
			}
		}

		command := exec.CommandContext(ctx, npm, "ci", "--ignore-scripts", "--no-audit", "--no-fund")
		command.Dir = dir
		command.Env = Environ(t.Source, map[string]string{"npm_config_update_notifier": "false"})
		command.Stdout, command.Stderr = t.Output, t.Output

		if err := command.Run(); err != nil {
			return fmt.Errorf("install the skills CLI %s (npm ci): %w", SkillsVersion, err)
		}

		if !skillsIntact(dir) {
			return errors.New("npm ci did not install the skills CLI " + SkillsVersion)
		}

		return nil
	}, skillsIntact)
}

// install fills a new directory next to final with fill and renames it to
// final, so final is either absent, the previous install, or complete. A
// final another hep completed meanwhile (intact) is kept.
func install(final string, fill func(dir string) error, intact func(dir string) bool) error {
	parent := filepath.Dir(final)
	if err := os.MkdirAll(parent, 0o755); err != nil { //nolint:gosec // G301: public programs.
		return err
	}

	dir, err := os.MkdirTemp(parent, "."+filepath.Base(final)+"-")
	if err != nil {
		return err
	}

	defer os.RemoveAll(dir) //nolint:errcheck // gone after the rename; otherwise a scratch directory.

	if err = os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: public programs.
		return err
	}

	if err = fill(dir); err != nil {
		return err
	}

	if err = os.Rename(dir, final); err == nil {
		return nil
	}

	if intact(final) {
		return nil
	}

	if err = os.RemoveAll(final); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return os.Rename(dir, final)
}
