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
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// Pin is a pinned agnthub release: hep downloads the archive for its
// platform from BaseURL, installs it only when the archive's SHA-256 is the
// one compiled in and the binary in it is the one compiled in, and reuses an
// installed binary only while it still is.
type Pin struct {
	// Assets are the release's files by platform (<goos>_<goarch>).
	Assets  map[string]Asset
	Version string
	// BaseURL is the release's download directory.
	BaseURL string
}

// Asset is one platform's release archive and the binary in it.
type Asset struct {
	Archive string
	// ArchiveSHA256 and BinarySHA256 are hex SHA-256 digests.
	ArchiveSHA256, BinarySHA256 string
}

// Agnthub is agnthub 0.11.0: the archive hashes are agnthub-cli@0.11.0's
// checksums.json, the binary hashes those of the binaries in the verified
// archives.
var Agnthub = Pin{
	Version: "0.11.0",
	BaseURL: "https://github.com/agnthub-sh/agnthub/releases/download/v0.11.0",
	Assets: map[string]Asset{
		"linux_amd64": {
			"agnthub_0.11.0_linux_amd64.tar.gz",
			"dc1ba98629955223285b8cbf4010b9f813ceba552840af5c4f1643e546d3c65c",
			"0ae15ac0c83af33573a0c4efe06636e7446d62fd4597242c3132d1aaaeee6ea0",
		},
		"linux_arm64": {
			"agnthub_0.11.0_linux_arm64.tar.gz",
			"67bf209413a8fcaa9ace8cde57abaa06dddaf743fe786997db9a106a2d1db74f",
			"f625510824727285065a89e4b445685eff7143c470015c50836b9ac2af95afe6",
		},
		"darwin_amd64": {
			"agnthub_0.11.0_darwin_amd64.tar.gz",
			"4c9f37fc79d91ee2c408789c1bb478131823eee9f65ad1530acc00dbd3aae539",
			"c34af38fd011194c11320e6f089a16fa069f8169b06a29b6f95a39ec699f7dff",
		},
		"darwin_arm64": {
			"agnthub_0.11.0_darwin_arm64.tar.gz",
			"57fb1608c0d5732293efd1a6d05ee4bedf25c22b43d58cf37fe99f622f83adf3",
			"0e5603ec666589effaccce5ced5e07fc98ec45b9a21a20e60ebfa3776d1bbbd8",
		},
		"windows_amd64": {
			"agnthub_0.11.0_windows_amd64.zip",
			"65542becfee54c89bb4e902415fe3916aaa0c7f44fcbbf97c992a396ab221ef8",
			"24cd01a36f821bacbfac39cd781cc1cbf078e142ae1e81ae4c0a7a939adab654",
		},
		"windows_arm64": {
			"agnthub_0.11.0_windows_arm64.zip",
			"88e0122c298f3fc34c261518b55697622ef21835cca7e694516e700578241eba",
			"0ef61f4e61a23f05abf842fe96f82034a1b5b53b34066046c5351312e090d5c9",
		},
	},
}

// SkillsVersion is the pinned skills CLI, installed by `npm ci` from the
// embedded lockfile, whose integrity hashes are the check.
const SkillsVersion = "1.9.0"

// SkillsTreeSHA256 is the TreeHash of the node_modules `npm ci` installs
// from the embedded lockfile (npm's own .package-lock.json left out),
// computed from two separate installs: hep runs the skills CLI only while
// its installed files are exactly those.
const SkillsTreeSHA256 = "46f1614b713daecf67c14b37b7835e8b06385004754d3a82d17efcd18bd26314"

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
	// Installer is hep's skill installer for agnthub (skillInstallerScript),
	// which runs Skills.
	Installer string
}

// skillInstallerScript is the skill installer hep configures for agnthub:
// it runs the pinned skills CLI, found beside it in hep's tools directory
// (never a template argument, which agnthub would scan for placeholders), to
// add a skill only from a URL at the Registry's git origin ($1), checked as
// the skill is installed, whatever agnthub resolved since it planned.
const skillInstallerScript = `#!/bin/sh
# hep's skill installer for agnthub: the pinned skills CLI beside it adds
# a skill only from a URL at the Registry's git origin ($1).
skills="${0%/*}/skills/` + SkillsVersion + `/node_modules/.bin/skills"
git=$1
shift
if [ "$1" = add ]; then
	case $2 in
	"$git"/*) exec "$skills" "$@" ;;
	esac
fi
printf 'hep: refusing to install a skill from %s: not a URL at the Registry (%s)\n' "$2" "$git" >&2
exit 1
`

// Toolbox installs the pinned tools under Dir and finds them there.
type Toolbox struct {
	HTTP *http.Client
	// Source is the environment npm runs with (PATH finds npm and node).
	Source config.Source
	// Output receives npm's output.
	Output io.Writer
	Pin    Pin
	// Dir is hep's tools directory, $XDG_DATA_HOME/hep/tools.
	Dir string
	// SkillsTree is the pinned skills CLI's node_modules TreeHash.
	SkillsTree   string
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
		SkillsTree: SkillsTreeSHA256,
		GOOS:       runtime.GOOS, GOARCH: runtime.GOARCH, UserAgent: userAgent,
	}, nil
}

// Paths are where the tools are once installed.
func (t *Toolbox) Paths() Tools {
	return Tools{
		Agnthub:   filepath.Join(t.agnthubDir(), t.agnthubBinary()),
		Skills:    filepath.Join(t.skillsDir(), "node_modules", ".bin", "skills"),
		Installer: filepath.Join(t.Dir, "skill-installer"),
	}
}

// Ensure installs agnthub and the skills CLI, as asked, unless they are
// already installed intact, and returns their paths. Every directory from
// the tools up to / must be yours (or root's) and not writable by others,
// and so must every file of the tools; group-writable directories are
// reported to Output.
func (t *Toolbox) Ensure(ctx context.Context, agnthub, skills bool) (Tools, error) {
	if err := os.MkdirAll(t.Dir, 0o755); err != nil { //nolint:gosec // G301: public programs.
		return Tools{}, err
	}

	if err := t.checkChain(t.Dir); err != nil {
		return Tools{}, err
	}

	if agnthub {
		if err := t.ensureAgnthub(ctx); err != nil {
			return Tools{}, err
		}

		if err := t.checkChain(t.Paths().Agnthub); err != nil {
			return Tools{}, err
		}
	}

	if skills {
		if err := t.ensureSkills(ctx); err != nil {
			return Tools{}, err
		}

		if err := t.ensureInstaller(); err != nil {
			return Tools{}, err
		}

		if err := t.checkChain(t.Paths().Installer); err != nil {
			return Tools{}, err
		}
	}

	return t.Paths(), nil
}

// checkChain refuses a tool path another user could change, as hep refuses
// to run from one.
func (t *Toolbox) checkChain(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}

	groupWritable, reason := gateway.CheckChain(resolved)
	if reason != "" {
		return exit.New(exit.Blocked, "hep will not run tools from "+path+": "+reason+
			"; set XDG_DATA_HOME to a directory only you can write")
	}

	for _, writable := range groupWritable {
		fmt.Fprintln(t.Output, "hep: warning: "+writable+", whose members can replace the tools hep runs")
	}

	return nil
}

func (t *Toolbox) agnthubDir() string { return filepath.Join(t.Dir, "agnthub", t.Pin.Version) }

func (t *Toolbox) skillsDir() string { return filepath.Join(t.Dir, "skills", SkillsVersion) }

func (t *Toolbox) agnthubBinary() string {
	if t.GOOS == "windows" {
		return "agnthub.exe"
	}

	return "agnthub"
}

// agnthubIntact reports whether dir holds the pinned binary, a regular
// file.
func (t *Toolbox) agnthubIntact(dir string) bool {
	asset, ok := t.Pin.Assets[t.GOOS+"_"+t.GOARCH]
	if !ok {
		return false
	}

	digest, err := FileDigest(filepath.Join(dir, t.agnthubBinary()))

	return err == nil && digest == "sha256:"+asset.BinarySHA256
}

func (t *Toolbox) ensureAgnthub(ctx context.Context) error {
	final := t.agnthubDir()
	if t.agnthubIntact(final) {
		return nil
	}

	asset, ok := t.Pin.Assets[t.GOOS+"_"+t.GOARCH]
	if !ok {
		return exit.New(exit.Blocked, "agnthub "+t.Pin.Version+" has no release for "+t.GOOS+"/"+t.GOARCH)
	}

	return install(final, func(dir string) error {
		archive := filepath.Join(dir, asset.Archive)

		got, err := t.download(ctx, t.Pin.BaseURL+"/"+asset.Archive, archive)
		if err != nil {
			return err
		}

		if got != asset.ArchiveSHA256 {
			return exit.New(exit.Blocked, fmt.Sprintf("refusing agnthub %s: the download's SHA-256 is %s, "+
				"but hep pins %s", asset.Archive, got, asset.ArchiveSHA256))
		}

		binary := filepath.Join(dir, t.agnthubBinary())
		if t.GOOS == "windows" {
			err = extractZip(archive, t.agnthubBinary(), binary)
		} else {
			err = extractTarGz(archive, t.agnthubBinary(), binary)
		}

		if err != nil {
			return fmt.Errorf("agnthub %s: %w", asset.Archive, err)
		}

		if err = os.Remove(archive); err != nil {
			return err
		}

		if !t.agnthubIntact(dir) {
			return exit.New(exit.Blocked, "refusing agnthub "+asset.Archive+": the binary in it is not the one "+
				"hep pins")
		}

		return nil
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
// embedded package files, a node_modules whose TreeHash is the pinned one,
// every file and directory of it yours and not writable by others, and the
// skills executable resolving to a file inside it.
func (t *Toolbox) skillsIntact(dir string) bool {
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

	modules := filepath.Join(dir, "node_modules")
	if ownedTree(modules) != nil {
		return false
	}

	tree, err := TreeHash(modules, ".package-lock.json")
	if err != nil || tree != t.SkillsTree {
		return false
	}

	resolved, err := filepath.EvalSymlinks(filepath.Join(modules, ".bin", "skills"))
	if err != nil {
		return false
	}

	root, err := filepath.EvalSymlinks(modules)
	if err != nil {
		return false
	}

	info, err := os.Lstat(resolved)

	return err == nil && info.Mode().IsRegular() && strings.HasPrefix(resolved, root+string(filepath.Separator))
}

// ownedTree refuses a tree with an entry another user owns or can write,
// or a symlink that leaves it.
func ownedTree(dir string) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0o002 != 0 && entry.Type()&fs.ModeSymlink == 0 {
			return errors.New(path + " is another user's or writable by others")
		}

		if entry.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}

			rel, err := filepath.Rel(dir, filepath.Join(filepath.Dir(path), target))
			if err != nil || filepath.IsAbs(target) || rel == ".." ||
				strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return errors.New(path + " links outside the skills CLI")
			}
		}

		return nil
	})
}

// nodeFloor reads the pinned skills CLI's engines.node from the embedded
// lockfile: a ">=x.y.z" floor.
func nodeFloor() (gateway.Version, string, error) {
	body, err := skillsFiles.ReadFile("skills/package-lock.json")
	if err != nil {
		return gateway.Version{}, "", err
	}

	var lock struct {
		Packages map[string]struct {
			Engines struct {
				Node string `json:"node"`
			} `json:"engines"`
		} `json:"packages"`
	}

	if err = sonic.Unmarshal(body, &lock); err != nil {
		return gateway.Version{}, "", err
	}

	requirement := strings.TrimSpace(lock.Packages["node_modules/skills"].Engines.Node)

	floor, ok := gateway.ParseVersion(strings.TrimPrefix(requirement, ">="))
	if !ok || !strings.HasPrefix(requirement, ">=") || strings.ContainsAny(requirement, " |<") {
		return gateway.Version{}, "", errors.New("the skills CLI's lockfile has an engines.node hep cannot read: " +
			requirement)
	}

	return floor, requirement, nil
}

// Preflight refuses, before anything changes, a machine that cannot run the
// pinned skills CLI: node and npm on PATH, node at the CLI's engines.node.
func (t *Toolbox) Preflight(ctx context.Context) error {
	floor, requirement, err := nodeFloor()
	if err != nil {
		return err
	}

	need := "the skills CLI " + SkillsVersion + " needs Node.js " + requirement

	node, hasNode := gateway.LookPath(t.Source, "node")
	if _, hasNPM := gateway.LookPath(t.Source, "npm"); !hasNode || !hasNPM {
		return exit.New(exit.Blocked, need+" and npm: put node and npm on PATH and re-run")
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	command := exec.CommandContext(ctx, node, "--version") //nolint:gosec // G204: node found on PATH.
	command.Env = t.Source.Child(nil, config.NodeNames...)

	output, err := command.Output()
	if err != nil {
		return exit.With(exit.Blocked, fmt.Errorf("%s; `node --version` failed: %w", need, err))
	}

	version, ok := gateway.ParseVersion(string(output))
	if !ok {
		return exit.New(exit.Blocked, need+"; hep could not read `node --version`")
	}

	if version.Less(floor) {
		return exit.New(exit.Blocked, need+"; the node on PATH is "+version.String())
	}

	return nil
}

// SkillInstaller is agnthub's skill installer: hep's (tools.Installer),
// which runs the pinned skills CLI beside it as agnthub's default
// (skills.sh) runs it, for a source at the Registry's git origin git only.
// No argument but {source}, {skill} and {target} is a path agnthub could
// read a placeholder in.
func SkillInstaller(tools Tools, git string) gateway.SkillInstaller {
	return gateway.SkillInstaller{
		Executable: tools.Installer,
		Args: []string{
			git, "add", "{source}", "--skill", "{skill}", "--agent", "{target}", "--yes",
		},
		ProjectArgs: []string{},
		GlobalArgs:  []string{"--global"},
	}
}

// ensureInstaller writes hep's skill installer unless it already is
// skillInstallerScript, through a file renamed over it.
func (t *Toolbox) ensureInstaller() error {
	path := t.Paths().Installer

	info, err := os.Lstat(path)
	if err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o755 {
		//nolint:gosec // G304: hep's own tool under its tools directory.
		if body, err := os.ReadFile(path); err == nil && string(body) == skillInstallerScript {
			return nil
		}
	}

	return writeAtomic(path, []byte(skillInstallerScript), 0o755)
}

// npmMirror is the person's npm registry mirror, from the first
// npm_config_registry variable (any case, in name order), when it is an
// absolute https URL with no userinfo, query or fragment: npm's
// replace-registry-host rewrites the pinned lock's registry.npmjs.org URLs to
// it, which mirror-only networks need for a cold install. Any other value
// (a password or token in the URL, plain http, a relative URL) is dropped:
// the install then goes to registry.npmjs.org.
func npmMirror(source config.Source) (name, mirror string, ok bool) {
	for key, value := range source {
		if strings.EqualFold(key, "npm_config_registry") && (name == "" || key < name) {
			name, mirror = key, strings.TrimSpace(value)
		}
	}

	if name == "" || strings.ContainsAny(mirror, "?#@ \t\r\n\\") {
		return "", "", false
	}

	u, err := url.Parse(mirror)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || u.Opaque != "" {
		return "", "", false
	}

	return name, mirror, true
}

func (t *Toolbox) ensureSkills(ctx context.Context) error {
	npm, hasNPM := gateway.LookPath(t.Source, "npm")
	if !hasNPM {
		return exit.New(exit.Blocked, "npm is not on PATH; it installs the skills CLI "+SkillsVersion)
	}

	final := t.skillsDir()
	if t.skillsIntact(final) {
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
		extra := map[string]string{"npm_config_update_notifier": "false"}

		if name, mirror, ok := npmMirror(t.Source); ok {
			extra[name] = mirror
		}

		command.Env = t.Source.Child(extra, config.Names(config.NetworkNames, config.NodeNames, config.NPMNames)...)
		command.Stdout, command.Stderr = t.Output, t.Output

		if err := command.Run(); err != nil {
			return fmt.Errorf("install the skills CLI %s (npm ci): %w", SkillsVersion, err)
		}

		if !t.skillsIntact(dir) {
			return exit.New(exit.Blocked, "refusing the skills CLI "+SkillsVersion+": npm ci did not install "+
				"exactly the files hep pins")
		}

		return nil
	}, t.skillsIntact)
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
