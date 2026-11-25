package cli_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

const (
	agentCommit = "ed74d115b7fb7026a22a4f816a8e3250f425e3b4"
	skillCommit = "e4bb5d960d87126ff3b3a8af1a104b7db67560ba"
	// skillsTool is where hep installs the pinned skills CLI in a fixture.
	skillsTool = ".local/share/hep/tools/skills/1.9.0/node_modules/.bin/skills"
)

// fakeTool is a tool that logs its arguments to ~/tools.log and the
// environment the Registry gives it to ~/tools.env.
func fakeTool(name string) string {
	return "#!/bin/sh\nprintf '%s\\n' \"" + name + " $*\" >> \"$HOME/tools.log\"\n" +
		`printf '%s|%s|%s|%s|%s|%s|%s\n' "$GIT_CONFIG_COUNT" "$GIT_CONFIG_KEY_1" "$GIT_CONFIG_KEY_2" ` +
		`"$GIT_CONFIG_KEY_3" "$GIT_CONFIG_VALUE_3" "$SKILLS_DOWNLOAD_URL" "$DO_NOT_TRACK" >> "$HOME/tools.env"` + "\n"
}

// fakeNPM's `ci` installs the fake skills CLI from $FAKE_SKILLS.
const fakeNPM = `#!/bin/sh
/bin/mkdir -p node_modules/skills node_modules/.bin
printf '{"version":"1.9.0"}' > node_modules/skills/package.json
/bin/cp "$FAKE_SKILLS" node_modules/.bin/skills
`

func writeScript(t *testing.T, path, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G306: a fake program.
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
}

// registryFixture is a fixture with a fake hepos Registry (two pages of
// agents, one skill), a fake agnthub release pinned by its hash, and npm and
// node on PATH. registryRequests counts the Registry's API requests.
func newRegistryFixture(t *testing.T) (*fixture, *atomic.Int64) {
	t.Helper()

	f := newFixture(t)
	writeScript(t, f.path("bin/fake-skills"), fakeTool("skills"))
	writeScript(t, f.path("bin/npm"), fakeNPM)
	writeScript(t, f.path("bin/node"), "#!/bin/sh\n")

	f.env = config.Source{
		"FAKE_SKILLS":      f.path("bin/fake-skills"),
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.askPass", "GIT_CONFIG_VALUE_0": "",
	}

	asset := "agnthub_9.9.9_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	archive := tarGz(t, "agnthub", fakeTool("agnthub"))
	sum := sha256.Sum256(archive)

	var requests atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases/"+asset {
			if _, err := w.Write(archive); err != nil {
				t.Error(err)
			}

			return
		}

		requests.Add(1)

		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		var page string

		switch {
		case r.URL.Path == "/v1/agents" && r.URL.Query().Get("before") == "":
			page = `{"agents":[` + catalogEntry("reviewer", "approved", "agents", agentCommit) + `,` +
				catalogEntry("draft", "pending", "agents", agentCommit) + `],"next":"c1"}`
		case r.URL.Path == "/v1/agents" && r.URL.Query().Get("before") == "c1":
			page = `{"agents":[` + catalogEntry("planner", "approved", "agents", agentCommit) + `],"next":null}`
		case r.URL.Path == "/v1/skills":
			page = `{"skills":[` + catalogEntry("pdf", "approved", "skills", skillCommit) + `],"next":null}`
		default:
			w.WriteHeader(http.StatusNotFound)

			return
		}

		if _, err := w.Write([]byte(page)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	f.registryURL = server.URL
	f.agnthub = &registry.Pin{
		Version: "9.9.9",
		BaseURL: server.URL + "/releases",
		SHA256:  map[string]string{asset: hex.EncodeToString(sum[:])},
	}

	return f, &requests
}

func catalogEntry(name, state, repo, commit string) string {
	return `{"name":"` + name + `","state":"` + state + `","source":{"url":"https://github.com/acme/` + repo +
		`.git"},"latest":{"commit":"` + commit + `","description":"The ` + name + `"}}`
}

func tarGz(t *testing.T, name, body string) []byte {
	t.Helper()

	var buf bytes.Buffer

	zipped := gzip.NewWriter(&buf)
	archive := tar.NewWriter(zipped)

	if err := archive.WriteHeader(&tar.Header{
		Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := archive.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}

	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}

	if err := zipped.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// toolRuns is what the fake tools ran, one command per line.
func (f *fixture) toolRuns() []string {
	if !f.exists("tools.log") {
		return nil
	}

	return strings.Split(strings.TrimSpace(f.read("tools.log")), "\n")
}

// TestRegistryInstallAndUninstall: hep installs the pinned tools, points
// agnthub's skill installer at the pinned skills CLI, runs each tool at the
// approved commit from the Registry's git origin with the key only in git's
// environment, records what it installed, and removes all of it again.
func TestRegistryInstallAndUninstall(t *testing.T) {
	t.Parallel()

	f, requests := newRegistryFixture(t)
	f.write(".config/agnthub/config.yaml", "apiKey: mine\n")
	before := f.snapshot()

	stdout, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--agent", "reviewer",
		"--skill", "pdf", "--harness", "omp,claude-code,pi")
	if code != 0 {
		t.Fatalf("install registry = %d, %q, %q", code, stdout, stderr)
	}

	git := f.registryURL + "/git"

	want := []string{
		"agnthub add " + git + "/github.com/acme/agents.git#" + agentCommit +
			" --agent reviewer --harness omp --harness claude --global --yes",
		"skills add " + git + "/github.com/acme/skills.git#" + skillCommit +
			" --skill pdf --agent claude-code pi --global --yes",
	}
	if got := f.toolRuns(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tools ran %q, want %q", got, want)
	}

	// The key is git's header for the Registry's origin only, after the git
	// settings already set; never an argument or in hep's output.
	env := "4|url." + git + "/github.com/.insteadOf|url." + git + "/gitlab.com/.insteadOf|http." + git +
		"/.extraHeader|Authorization: Bearer " + testKey + "|" + git + "/skills-sh|1"
	if got := f.read("tools.env"); got != env+"\n"+env+"\n" {
		t.Fatalf("tool environment:\n%s", got)
	}

	if strings.Contains(f.read("tools.log")+stdout+stderr, testKey) || requests.Load() != 3 {
		t.Fatalf("key on an argument or output, or %d Registry requests", requests.Load())
	}

	if f.ring.secrets[credentials.Service+"/registry-qa"] != testKey {
		t.Fatal("the Registry's key is not stored as registry-qa")
	}

	wantConfig := "apiKey: mine\nskillInstaller:\n  executable: " + f.path(skillsTool) + "\n"
	if got := f.read(".config/agnthub/config.yaml"); got != wantConfig {
		t.Fatalf("agnthub config:\n%s", got)
	}

	status, _, code := f.run("", "status", "--json")

	var report struct {
		Registry struct {
			Key      string `json:"key"`
			Packages []struct {
				Kind, Name, Harness, Source, Commit string
			} `json:"packages"`
		} `json:"registry"`
	}

	if code != 0 || sonic.Unmarshal([]byte(status), &report) != nil || report.Registry.Key != "keyring" ||
		len(report.Registry.Packages) != 4 {
		t.Fatalf("status = %d, %s", code, status)
	}

	// A re-run finds everything installed at the approved commits.
	stdout, stderr, code = f.run("", "install", "registry", "--yes", "--agent", "reviewer", "--skill", "pdf",
		"--harness", "omp,claude-code,pi")
	if code != 0 || strings.Count(stdout, "up to date") != 2 || len(f.toolRuns()) != 2 {
		t.Fatalf("re-install = %d, %q, %q", code, stdout, stderr)
	}

	// Pi alone: the skill stays for Claude Code, so only Pi's agent goes.
	if _, stderr, code = f.run("", "uninstall", "registry", "--yes", "--harness", "pi"); code != 0 {
		t.Fatalf("uninstall --harness pi = %d, %q", code, stderr)
	}

	if got := f.toolRuns(); got[len(got)-1] != "skills remove pdf --agent pi --global --yes" ||
		!strings.Contains(f.read(".config/agnthub/config.yaml"), "skillInstaller") {
		t.Fatalf("after removing from Pi: %q", got)
	}

	if _, stderr, code = f.run("", "uninstall", "registry", "--yes"); code != 0 {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	runs := f.toolRuns()
	if strings.Join(
		runs[len(runs)-2:],
		"\n",
	) != "agnthub remove reviewer --harness omp --harness claude --global --yes\n"+
		"skills remove pdf --global --yes" {
		t.Fatalf("uninstall ran %q", runs)
	}

	after := f.snapshot()

	for rel := range after {
		if strings.HasPrefix(rel, ".local/share/hep/tools/") || strings.HasPrefix(rel, "tools.") ||
			rel == ".config/hep/gateway/install.json" {
			delete(after, rel)
		}
	}

	assertSame(t, before, after, "uninstall registry")

	if stdout, _, _ = f.run("", "status"); !strings.Contains(stdout, "Run `hep install registry`") {
		t.Fatalf("status after uninstall:\n%s", stdout)
	}
}

// TestRegistryNeedsPicks: without --agent or --skill and without a terminal
// hep installs nothing (never the whole catalogue), and an unknown name is
// not echoed.
func TestRegistryNeedsPicks(t *testing.T) {
	t.Parallel()

	f, requests := newRegistryFixture(t)

	_, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--harness", "omp")
	if code != int(exit.Usage) || !strings.Contains(stderr, "--agent") || requests.Load() != 0 {
		t.Fatalf("--yes without picks = %d, %q (%d requests)", code, stderr, requests.Load())
	}

	_, stderr, code = f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--harness", "omp",
		"--agent", "hep-v1-pastedbymistake")
	if code != int(exit.NotFound) || strings.Contains(stderr, "pastedbymistake") || f.toolRuns() != nil ||
		f.exists(".config/agnthub/config.yaml") {
		t.Fatalf("an unknown agent = %d, %q", code, stderr)
	}

	// A skill cannot go into omp.
	_, stderr, code = f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--harness", "omp",
		"--skill", "pdf")
	if code != int(exit.Blocked) || f.toolRuns() != nil {
		t.Fatalf("a skill for omp = %d, %q", code, stderr)
	}
}

// TestRegistryRefusesAnotherAgnthub: an agnthub archive without the pinned
// SHA-256 is never installed or run, and nothing is configured.
func TestRegistryRefusesAnotherAgnthub(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	for asset := range f.agnthub.SHA256 {
		f.agnthub.SHA256[asset] = strings.Repeat("0", 64)
	}

	_, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "SHA-256") || f.toolRuns() != nil ||
		f.exists(".config/agnthub/config.yaml") || f.exists(".local/share/hep/tools/agnthub/9.9.9") {
		t.Fatalf("a tampered agnthub = %d, %q", code, stderr)
	}
}

// TestRegistryPicker: in a terminal the person picks from the approved
// catalogue (nothing ticked) and from the harnesses that take it.
func TestRegistryPicker(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.ring.secrets[credentials.Service+"/registry-qa"] = testKey
	f.terminal = true
	// Catalogue: 1 reviewer, 2 planner, 3 pdf; Enter at a picker with
	// nothing ticked asks again. Then every harness that takes skills, and
	// yes.
	f.stdin = strings.NewReader("\n3\n\n\ny\n")

	stdout, stderr, code := f.run("", "install", "registry")
	if code != 0 || !strings.Contains(stderr, "Tick at least one") ||
		!strings.Contains(stderr, "2. [ ] agent planner") {
		t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
	}

	want := "skills add " + f.registryURL + "/git/github.com/acme/skills.git#" + skillCommit +
		" --skill pdf --agent claude-code codex opencode pi --global --yes"
	if got := f.toolRuns(); len(got) != 1 || got[0] != want {
		t.Fatalf("tools ran %q", got)
	}
}
