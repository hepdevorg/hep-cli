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

// release is a tar.gz holding a LICENSE and binary, and its SHA-256.
func release(t *testing.T, binary string) ([]byte, string) {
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

	sum := sha256.Sum256(buf.Bytes())

	return buf.Bytes(), hex.EncodeToString(sum[:])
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

func testToolbox(t *testing.T, server *httptest.Server, hash string) *Toolbox {
	t.Helper()

	return &Toolbox{
		HTTP: server.Client(), Source: config.Source{"HOME": t.TempDir()}, Output: &bytes.Buffer{},
		Pin: Pin{
			Version: "9.9.9", BaseURL: server.URL + "/v9.9.9",
			SHA256: map[string]string{"agnthub_9.9.9_linux_amd64.tar.gz": hash},
		},
		Dir: filepath.Join(t.TempDir(), "tools"), GOOS: "linux", GOARCH: "amd64", UserAgent: "hep/test",
	}
}

// TestAgnthubVerifiedThenReused: the archive is installed only with the
// pinned hash, reused while the binary is what hep recorded, and replaced
// once it is not.
func TestAgnthubVerifiedThenReused(t *testing.T) {
	t.Parallel()

	body, hash := release(t, fakeAgnthub)
	server, downloads := releaseServer(t, body)
	box := testToolbox(t, server, hash)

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

	if info, err := os.Stat(binary); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("binary mode: %v, %v", info, err)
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

// TestAgnthubRefusesAnotherArchive: a download without the pinned hash is
// refused and leaves nothing installed.
func TestAgnthubRefusesAnotherArchive(t *testing.T) {
	t.Parallel()

	body, _ := release(t, fakeAgnthub)
	server, _ := releaseServer(t, body)
	box := testToolbox(t, server, strings.Repeat("0", 64))

	err := box.ensureAgnthub(t.Context())
	if exit.CodeOf(err) != exit.Blocked || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("a mismatching archive = %v", err)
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

// fakeNPM is an npm whose `ci` installs a fake skills package and logs its
// arguments.
const fakeNPM = `#!/bin/sh
printf '%s\n' "$*" >> "$HOME/npm.log"
/bin/mkdir -p node_modules/skills node_modules/.bin
printf '{"version":"1.9.0"}' > node_modules/skills/package.json
printf '#!/bin/sh\n' > node_modules/.bin/skills
/bin/chmod 755 node_modules/.bin/skills
`

// TestSkillsFromTheLockfile: npm ci installs the embedded lockfile once;
// without npm on PATH hep says what it needs.
func TestSkillsFromTheLockfile(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	bin := filepath.Join(home, "bin")

	box := &Toolbox{
		Source: config.Source{"HOME": home, "PATH": bin}, Output: &bytes.Buffer{},
		Dir: filepath.Join(home, "tools"),
	}

	err := box.ensureSkills(t.Context())
	if exit.CodeOf(err) != exit.Blocked || !strings.Contains(err.Error(), "Node.js") {
		t.Fatalf("without npm = %v", err)
	}

	for name, body := range map[string]string{"npm": fakeNPM, "node": "#!/bin/sh\n"} {
		if err := os.MkdirAll(bin, 0o700); err != nil {
			t.Fatal(err)
		}

		//nolint:gosec // G306: a fake program.
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for range 2 {
		if err := box.ensureSkills(context.Background()); err != nil {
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

	if _, err = os.Stat(box.Paths().Skills); err != nil {
		t.Fatal(err)
	}
}
