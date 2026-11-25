package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const fakeAgnthub = "#!/bin/sh\necho agnthub\n"

func sum(body []byte) string {
	digest := sha256.Sum256(body)

	return hex.EncodeToString(digest[:])
}

// release is a tar.gz holding a LICENSE and binary.
func release(t *testing.T, binary string) []byte {
	t.Helper()

	var buf bytes.Buffer

	zipped := gzip.NewWriter(&buf)
	archive := tar.NewWriter(zipped)

	for _, file := range []struct{ name, body string }{{"LICENSE", "license"}, {"agnthub", binary}} {
		if err := archive.WriteHeader(&tar.Header{
			Name: file.name, Mode: 0o755, Size: int64(len(file.body)), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := archive.Write([]byte(file.body)); err != nil {
			t.Fatal(err)
		}
	}

	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}

	if err := zipped.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// releaseServer serves body as the linux/amd64 asset and counts downloads.
func releaseServer(t *testing.T, body []byte) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var downloads atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v9.9.9/agnthub_9.9.9_linux_amd64.tar.gz" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		downloads.Add(1)

		if _, err := w.Write(body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	return server, &downloads
}

func testToolbox(t *testing.T, server *httptest.Server, asset Asset) *Toolbox {
	t.Helper()

	return &Toolbox{
		HTTP: server.Client(), Source: config.Source{"HOME": t.TempDir()}, Output: &bytes.Buffer{},
		Pin: Pin{
			Version: "9.9.9", BaseURL: server.URL + "/v9.9.9", Assets: map[string]Asset{"linux_amd64": asset},
		},
		Dir: filepath.Join(t.TempDir(), "tools"), GOOS: "linux", GOARCH: "amd64", UserAgent: "hep/test",
	}
}

// TestAgnthubVerifiedThenReused: the archive is installed only with the
// pinned hashes, reused while the binary is the pinned one, and replaced
// once it is not.
func TestAgnthubVerifiedThenReused(t *testing.T) {
	t.Parallel()

	body := release(t, fakeAgnthub)
	server, downloads := releaseServer(t, body)
	box := testToolbox(t, server, Asset{
		Archive: "agnthub_9.9.9_linux_amd64.tar.gz", ArchiveSHA256: sum(body), BinarySHA256: sum([]byte(fakeAgnthub)),
	})

	for range 2 {
		if err := box.ensureAgnthub(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	binary := box.Paths().Agnthub

	got, err := os.ReadFile(binary) //nolint:gosec // G304: the test's own tools directory.
	if err != nil || string(got) != fakeAgnthub || downloads.Load() != 1 {
		t.Fatalf("installed %q, %v after %d downloads", got, err, downloads.Load())
	}

	if entries, err := os.ReadDir(filepath.Dir(binary)); err != nil || len(entries) != 1 {
		t.Fatalf("the install holds more than the binary: %v, %v", entries, err)
	}

	//nolint:gosec // G306: a fake program.
	if err = os.WriteFile(binary, []byte("#!/bin/sh\necho tampered\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err = box.ensureAgnthub(t.Context()); err != nil {
		t.Fatal(err)
	}

	got, err = os.ReadFile(binary) //nolint:gosec // G304: the test's own tools directory.
	if err != nil || string(got) != fakeAgnthub || downloads.Load() != 2 {
		t.Fatalf("a changed binary is not replaced: %q, %v after %d downloads", got, err, downloads.Load())
	}
}

// TestAgnthubRefusesAnotherRelease: an archive without the pinned hash, or
// holding another binary than the pinned one, is refused and leaves nothing
// installed.
func TestAgnthubRefusesAnotherRelease(t *testing.T) {
	t.Parallel()

	body := release(t, fakeAgnthub)
	server, _ := releaseServer(t, body)

	for _, asset := range []Asset{
		{Archive: "agnthub_9.9.9_linux_amd64.tar.gz", ArchiveSHA256: strings.Repeat("0", 64)},
		{
			Archive: "agnthub_9.9.9_linux_amd64.tar.gz", ArchiveSHA256: sum(body),
			BinarySHA256: strings.Repeat("0", 64),
		},
	} {
		box := testToolbox(t, server, asset)

		err := box.ensureAgnthub(t.Context())
		if exit.CodeOf(err) != exit.Blocked || !strings.Contains(err.Error(), "refusing") {
			t.Fatalf("%+v = %v", asset, err)
		}

		entries, err := os.ReadDir(filepath.Join(box.Dir, "agnthub"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("left behind: %v, %v", entries, err)
		}

		box.GOARCH = "mips"
		if err = box.ensureAgnthub(t.Context()); exit.CodeOf(err) != exit.Blocked {
			t.Fatalf("an unpinned platform = %v", err)
		}
	}
}

// TestToolsDirectoryMustBePrivate: hep runs no tool from a directory
// another user could change (here below a world-writable directory, like
// the shared /tmp).
func TestToolsDirectoryMustBePrivate(t *testing.T) {
	t.Parallel()

	shared := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}

	// Chmod: the umask would drop the other-writable bits from Mkdir. The
	// test needs a directory others can write, as /tmp is.
	if err := os.Chmod(shared, 0o1777); err != nil { //nolint:gosec // deliberately shared
		t.Fatal(err)
	}

	box := &Toolbox{Output: &bytes.Buffer{}, Dir: filepath.Join(shared, "tools")}
	if _, err := box.Ensure(t.Context(), true, true); exit.CodeOf(err) != exit.Blocked ||
		!strings.Contains(err.Error(), "writable by others") {
		t.Fatalf("a tools directory below a world-writable directory = %v", err)
	}
}

// fakeNPM is an npm whose `ci` installs a fake skills package and logs its
// arguments.
const fakeNPM = `#!/bin/sh
printf '%s\n' "$*" >> "$HOME/npm.log"
/bin/mkdir -p node_modules/skills node_modules/.bin
printf '{"version":"1.9.0"}' > node_modules/skills/package.json
printf '#!/bin/sh\n' > node_modules/.bin/skills
/bin/chmod 755 node_modules/.bin/skills
`

func writeProgram(t *testing.T, path, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G306: a fake program.
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
}

// TestSkillsFromTheLockfile: npm ci installs the embedded lockfile; the
// install is used only while its files are the pinned tree, else npm runs
// again, and an install of other files is refused; without npm on PATH hep
// says what it needs.
func TestSkillsFromTheLockfile(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	bin := filepath.Join(home, "bin")

	// The tree fakeNPM installs.
	tree := filepath.Join(t.TempDir(), "node_modules")
	writeProgram(t, filepath.Join(tree, ".bin", "skills"), "#!/bin/sh\n")
	writeProgram(t, filepath.Join(tree, "skills", "package.json"), `{"version":"1.9.0"}`)

	pinned, err := TreeHash(tree)
	if err != nil {
		t.Fatal(err)
	}

	box := &Toolbox{
		Source: config.Source{"HOME": home, "PATH": bin}, Output: &bytes.Buffer{},
		Dir: filepath.Join(home, "tools"), SkillsTree: pinned,
	}

	if err = box.ensureSkills(t.Context()); exit.CodeOf(err) != exit.Blocked || !strings.Contains(err.Error(), "npm") {
		t.Fatalf("without npm = %v", err)
	}

	writeProgram(t, filepath.Join(bin, "npm"), fakeNPM)

	for range 2 {
		if err = box.ensureSkills(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	log, err := os.ReadFile(filepath.Join(home, "npm.log")) //nolint:gosec // G304: the test's home.
	if err != nil || string(log) != "ci --ignore-scripts --no-audit --no-fund\n" {
		t.Fatalf("npm ran %q, %v", log, err)
	}

	lock, err := os.ReadFile(filepath.Join(box.skillsDir(), "package-lock.json"))
	if err != nil || !strings.Contains(string(lock), `"skills": "1.9.0"`) {
		t.Fatalf("lockfile: %v", err)
	}

	// A changed file is not run: npm installs the pinned files again.
	cli := filepath.Join(box.skillsDir(), "node_modules", "skills", "package.json")
	if err = os.WriteFile(cli, []byte(`{"version":"1.9.0","x":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err = box.ensureSkills(t.Context()); err != nil {
		t.Fatal(err)
	}

	log, err = os.ReadFile(filepath.Join(home, "npm.log")) //nolint:gosec // G304: the test's home.
	if err != nil || strings.Count(string(log), "ci") != 2 {
		t.Fatalf("npm ran %q after a change, %v", log, err)
	}

	box.SkillsTree = strings.Repeat("0", 64)
	if err = box.ensureSkills(t.Context()); exit.CodeOf(err) != exit.Blocked ||
		!strings.Contains(err.Error(), "exactly the files hep pins") {
		t.Fatalf("an install of other files = %v", err)
	}
}

// TestPreflightChecksNode: node must be on PATH at the skills CLI's
// engines.node (>=22.20.0, from the embedded lockfile), with npm.
func TestPreflightChecksNode(t *testing.T) {
	t.Parallel()

	box := &Toolbox{Source: config.Source{"HOME": t.TempDir(), "PATH": t.TempDir()}}

	if err := box.Preflight(t.Context()); exit.CodeOf(err) != exit.Blocked || !strings.Contains(err.Error(), "PATH") {
		t.Fatalf("without node = %v", err)
	}

	for version, ok := range map[string]bool{"v22.19.9": false, "v22.20.0": true, "v24.1.0": true, "v18.20.4": false} {
		bin := t.TempDir()
		writeProgram(t, filepath.Join(bin, "npm"), "#!/bin/sh\n")
		writeProgram(t, filepath.Join(bin, "node"), "#!/bin/sh\necho "+version+"\n")
		box.Source["PATH"] = bin

		err := box.Preflight(t.Context())
		if (err == nil) != ok || err != nil && (exit.CodeOf(err) != exit.Blocked || !strings.Contains(err.Error(),
			">=22.20.0")) {
			t.Fatalf("node %s = %v", version, err)
		}
	}
}
