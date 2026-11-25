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
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

const (
	agentCommit = "ed74d115b7fb7026a22a4f816a8e3250f425e3b4"
	// greeterCommit is greeter's newest approved version; its latest is
	// pending.
	greeterCommit = "aff8770d8609ae4c7d9224615be9c3ba3640c59a"
	skillCommit   = "e4bb5d960d87126ff3b3a8af1a104b7db67560ba"
	greeterID     = "01a213e2-968d-70e8-9e6b-b52efefaef26"
)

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

// toolScript runs the test binary as the fake tool (registry_fake_test.go).
func toolScript(t *testing.T, tool string) string {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	return "#!/bin/sh\n" + fakeToolEnv + "=" + tool + " exec '" + self + "' \"$@\"\n"
}

// newRegistryFixture is a fixture with a fake hepos Registry, a fake
// agnthub release pinned by its hashes, npm and node 22.21.1 on PATH, and
// the tools directory where only the test user can write. requests counts
// the Registry's API requests.
func newRegistryFixture(t *testing.T) (*fixture, *atomic.Int64) {
	t.Helper()

	f := newFixture(t)
	writeScript(t, f.path("bin/fake-skills"), toolScript(t, "skills"))
	writeScript(t, f.path("bin/npm"), fakeNPM)
	writeScript(t, f.path("bin/node"), "#!/bin/sh\necho v22.21.1\n")

	f.env = config.Source{
		"FAKE_SKILLS": f.path("bin/fake-skills"), "XDG_DATA_HOME": privateDir(t),
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.askPass", "GIT_CONFIG_VALUE_0": "",
	}

	binary := toolScript(t, "agnthub")
	archive := tarGz(t, "agnthub", binary)
	archiveSum, binarySum := sha256.Sum256(archive), sha256.Sum256([]byte(binary))
	asset := "agnthub_9.9.9_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"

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

		body, ok := registryCatalog(r)
		if !ok {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		if _, err := w.Write([]byte(body)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	f.registryURL = server.URL
	f.agnthub = &registry.Pin{
		Version: "9.9.9", BaseURL: server.URL + "/releases",
		Assets: map[string]registry.Asset{runtime.GOOS + "_" + runtime.GOARCH: {
			Archive: asset, ArchiveSHA256: hex.EncodeToString(archiveSum[:]),
			BinarySHA256: hex.EncodeToString(binarySum[:]),
		}},
	}

	return f, &requests
}

// registryCatalog answers the fake Registry: two pages of agents (planner
// in two sources; greeter's latest pending, its newest approved version in
// its detail; draft never approved) and one skill.
func registryCatalog(r *http.Request) (string, bool) {
	switch {
	case r.URL.Path == "/v1/agents" && r.URL.Query().Get("before") == "":
		return `{"agents":[` + catalogEntry("", "reviewer", "approved", "acme/agents", agentCommit) + `,` +
			catalogEntry(greeterID, "greeter", "pending", "acme/agents", strings.Repeat("1", 40)) + `,` +
			catalogEntry("01a213e2-968d-70e8-9e6b-000000000000", "draft", "pending", "acme/agents", agentCommit) +
			`],"next":"c1"}`, true
	case r.URL.Path == "/v1/agents" && r.URL.Query().Get("before") == "c1":
		return `{"agents":[` + catalogEntry("", "planner", "approved", "acme/agents", agentCommit) + `,` +
			catalogEntry("", "planner", "approved", "other/agents", agentCommit) + `],"next":null}`, true
	case r.URL.Path == "/v1/agents/"+greeterID:
		return `{"current":{"commit":"` + greeterCommit + `","state":"approved","description":"Greets"}}`, true
	case r.URL.Path == "/v1/agents/01a213e2-968d-70e8-9e6b-000000000000":
		return `{"current":null}`, true
	case r.URL.Path == "/v1/skills":
		return `{"skills":[` + catalogEntry("", "pdf", "approved", "acme/skills", skillCommit) + `],"next":null}`, true
	default:
		return "", false
	}
}

func catalogEntry(id, name, state, repo, commit string) string {
	return `{"id":"` + id + `","name":"` + name + `","source":{"url":"https://github.com/` + repo +
		`"},"latest":{"commit":"` + commit + `","state":"` + state + `","description":"The ` + name + `"}}`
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

// registryPackages are the packages hep records.
func (f *fixture) registryPackages() []gateway.Package {
	f.t.Helper()

	status, _, code := f.run("", "status", "--json")

	var report struct {
		Registry struct {
			Packages []gateway.Package `json:"packages"`
		} `json:"registry"`
	}

	if code != 0 || sonic.Unmarshal([]byte(status), &report) != nil {
		f.t.Fatalf("status = %d, %s", code, status)
	}

	return report.Registry.Packages
}

// TestRegistryInstallAndUninstall: hep points agnthub's skill installer at
// the pinned skills CLI (every field, which an agent's skill dependency
// needs), runs each tool at the newest approved commit from the Registry's
// git origin with the key only in git's environment, records what it
// verified and the dependencies agnthub added, and removes all of it again:
// agents by their source-qualified key, the skill from the agents it was
// installed for and its shared copy once only shared readers are left.
func TestRegistryInstallAndUninstall(t *testing.T) {
	t.Parallel()

	f, requests := newRegistryFixture(t)
	f.write(".config/agnthub/config.yaml", "apiKey: mine\n")
	before := f.snapshot()

	stdout, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--agent", "reviewer",
		"--agent", "greeter", "--skill", "pdf", "--harness", "omp,claude-code,pi")
	if code != 0 {
		t.Fatalf("install registry = %d, %q, %q", code, stdout, stderr)
	}

	git := f.registryURL + "/git"

	want := []string{
		"agnthub add " + git + "/github.com/acme/agents.git#" + agentCommit +
			" --agent reviewer --harness omp --harness claude --global --yes",
		"agnthub add " + git + "/github.com/acme/agents.git#" + greeterCommit +
			" --agent greeter --harness omp --harness claude --global --yes",
		"skills add " + git + "/github.com/acme/skills.git#" + skillCommit +
			" --skill pdf --agent claude-code pi --global --yes",
	}
	if got := f.toolRuns(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tools ran %q, want %q", got, want)
	}

	// The key is git's header for the Registry's origin only, after the git
	// settings already set; git never prompts, uses no credential helper and
	// follows no redirect there. The key is never an argument or output.
	env := "count=6|prompt=0|skills=" + git + "/skills-sh|track=1|core.askPass=|url." + git +
		"/github.com/.insteadOf=https://github.com/|url." + git + "/gitlab.com/.insteadOf=https://gitlab.com/|http." +
		git + "/.followRedirects=false|credential." + git + "/.helper=|http." + git +
		"/.extraHeader=Authorization: Bearer " + testKey
	if got := f.read("tools.env"); got != strings.Repeat(env+"\n", 3) {
		t.Fatalf("tool environment:\n%s\nwant:\n%s", got, env)
	}

	// Two pages of agents, two details (greeter's latest is pending, draft
	// was never approved), one page of skills.
	if strings.Contains(f.read("tools.log")+stdout+stderr, testKey) || requests.Load() != 5 {
		t.Fatalf("key on an argument or output, or %d Registry requests", requests.Load())
	}

	if f.ring.secrets[credentials.Service+"/registry-qa"] != testKey {
		t.Fatal("the Registry's key is not stored as registry-qa")
	}

	wantConfig := "apiKey: mine\nskillInstaller:\n  executable: " +
		filepath.Join(f.env["XDG_DATA_HOME"], "hep/tools/skills/1.9.0/node_modules/.bin/skills") +
		"\n  args:\n    - add\n    - \"{source}\"\n    - \"--skill\"\n    - \"{skill}\"\n    - \"--agent\"\n" +
		"    - \"{target}\"\n    - \"--yes\"\n  projectArgs: []\n  globalArgs:\n    - \"--global\"\n"
	if got := f.read(".config/agnthub/config.yaml"); got != wantConfig {
		t.Fatalf("agnthub config:\n%s\nwant:\n%s", got, wantConfig)
	}

	packages := f.registryPackages()
	if len(packages) != 8 {
		t.Fatalf("recorded %+v", packages)
	}

	for _, p := range packages {
		if p.Pending || p.Path == "" && p.Kind != gateway.PackageDependency {
			t.Fatalf("not verified: %+v", p)
		}
	}

	// A re-run finds everything installed at the approved commits.
	stdout, stderr, code = f.run("", "install", "registry", "--yes", "--agent", "acme/agents:reviewer",
		"--agent", "greeter", "--skill", "pdf", "--harness", "omp,claude-code,pi")
	if code != 0 || strings.Count(stdout, "up to date") != 3 || len(f.toolRuns()) != 3 {
		t.Fatalf("re-install = %d, %q, %q", code, stdout, stderr)
	}

	// Pi alone: Claude Code's link to the shared copy keeps it, so hep
	// keeps Pi's record and says so.
	_, stderr, code = f.run("", "uninstall", "registry", "--yes", "--harness", "pi")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "stays") {
		t.Fatalf("uninstall --harness pi = %d, %q", code, stderr)
	}

	if runs := f.toolRuns(); runs[len(runs)-1] != "skills remove pdf --agent pi --global --yes" ||
		len(f.registryPackages()) != 8 {
		t.Fatalf("after removing from Pi: %q", runs)
	}

	// Codex now reads the shared copy too: the skills CLI keeps it until
	// hep names every agent that only reads it.
	if err := os.MkdirAll(f.path(".codex"), 0o700); err != nil {
		t.Fatal(err)
	}

	if _, stderr, code = f.run("", "uninstall", "registry", "--yes"); code != 0 {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	runs := f.toolRuns()
	// Agents go by agnthub's key, source and name (an https origin loses
	// its scheme there; the test origin is http).
	wantRemoval := []string{
		"agnthub remove git:" + git + "/github.com/acme/agents.git::reviewer --harness omp --harness claude " +
			"--global --yes",
		"agnthub remove git:" + git + "/github.com/acme/agents.git::greeter --harness omp --harness claude " +
			"--global --yes",
		"skills remove pdf --agent claude-code pi --global --yes",
		"skills list --global --json",
		"skills remove pdf --agent claude-code pi codex --global --yes",
		"agnthub remove --clean-dependencies fixture-greeter --global --yes",
	}
	if got := runs[len(runs)-len(wantRemoval):]; strings.Join(got, "\n") != strings.Join(wantRemoval, "\n") {
		t.Fatalf("uninstall ran %q, want %q", got, wantRemoval)
	}

	after := f.snapshot()

	for rel := range after {
		if strings.HasPrefix(rel, "tools.") || rel == ".config/hep/gateway/install.json" ||
			strings.HasSuffix(rel, "-lock.json") || strings.HasSuffix(rel, ".skill-lock.json") {
			delete(after, rel)
		}
	}

	assertSame(t, before, after, "uninstall registry")

	if stdout, _, _ = f.run("", "status"); !strings.Contains(stdout, "Run `hep install registry`") {
		t.Fatalf("status after uninstall:\n%s", stdout)
	}
}

// TestRegistryRecordsOnlyWhatToolsPlaced: a tool that reports success but
// places nothing leaves no record.
func TestRegistryRecordsOnlyWhatToolsPlaced(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["FAKE_AGNTHUB_PLACES_NOTHING"] = "1"

	_, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Failure) || !strings.Contains(stderr, "did not place it") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if packages := f.registryPackages(); len(packages) != 0 {
		t.Fatalf("recorded %+v", packages)
	}

	if _, stderr, code = f.run("", "uninstall", "registry", "--yes"); code != 0 ||
		f.exists(".config/agnthub/config.yaml") {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}
}

// TestRegistryRefusesOtherSources: a name the tools' locks have from
// another source is never installed over, and an install changed outside
// hep is never removed.
func TestRegistryRefusesOtherSources(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.write(".agents/.skill-lock.json", `{"version":3,"skills":{"pdf":{"sourceUrl":"https://github.com/x/y.git",`+
		`"commit":"`+skillCommit+`"}}}`)
	f.write(".config/agnthub/global-lock.json", `{"version":1,"agents":[{"source":{"kind":"github",`+
		`"locator":"x/agents","revision":"`+agentCommit+`"},"agent":"reviewer","origin":"direct","artifacts":[]}]}`)

	_, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--agent", "reviewer",
		"--skill", "pdf", "--harness", "claude-code")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "x/agents") ||
		!strings.Contains(stderr, "https://github.com/x/y.git") || f.toolRuns() != nil {
		t.Fatalf("install over other sources = %d, %q", code, stderr)
	}

	f.write(".agents/.skill-lock.json", `{"version":3,"skills":{}}`)

	if _, stderr, code = f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--skill", "pdf", "--harness",
		"claude-code"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	// The skill was updated outside hep: uninstall keeps it and its record.
	lock := strings.Replace(f.read(".agents/.skill-lock.json"), skillCommit, strings.Repeat("2", 40), 1)
	f.write(".agents/.skill-lock.json", lock)

	_, stderr, code = f.run("", "uninstall", "registry", "--yes")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "not what hep installed") ||
		len(f.registryPackages()) != 1 || !f.exists(".claude/skills/pdf") {
		t.Fatalf("uninstall of a changed skill = %d, %q", code, stderr)
	}
}

// TestRegistryNames: a name several sources have is refused bare and
// accepted qualified by its repository; a version whose latest is pending
// installs at its newest approved commit; an unknown name is not echoed.
func TestRegistryNames(t *testing.T) {
	t.Parallel()

	f, requests := newRegistryFixture(t)

	_, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--dry-run", "--agent", "planner",
		"--harness", "omp")
	if code != int(exit.Usage) || !strings.Contains(stderr, "acme/agents:planner") ||
		!strings.Contains(stderr, "other/agents:planner") {
		t.Fatalf("an ambiguous name = %d, %q", code, stderr)
	}

	stdout, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--dry-run", "--agent",
		"other/agents:planner", "--agent", "greeter", "--harness", "omp")
	if code != 0 || !strings.Contains(stdout, "/github.com/other/agents.git#"+agentCommit+" --agent planner") ||
		!strings.Contains(stdout, "agents.git#"+greeterCommit+" --agent greeter") {
		t.Fatalf("qualified = %d, %q, %q", code, stdout, stderr)
	}

	_, stderr, code = f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--harness", "omp",
		"--agent", "hep-v1-pastedbymistake")
	if code != int(exit.NotFound) || strings.Contains(stderr, "pastedbymistake") || f.toolRuns() != nil {
		t.Fatalf("an unknown agent = %d, %q", code, stderr)
	}

	if _, stderr, code = f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--harness", "omp",
		"--agent", "draft"); code != int(exit.NotFound) {
		t.Fatalf("an agent never approved = %d, %q", code, stderr)
	}

	if requests.Load() == 0 {
		t.Fatal("no Registry request")
	}
}

// TestRegistryNeedsPicks: without --agent or --skill and without a terminal
// hep installs nothing (never the whole catalogue), nor a skill into omp.
func TestRegistryNeedsPicks(t *testing.T) {
	t.Parallel()

	f, requests := newRegistryFixture(t)

	_, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--harness", "omp")
	if code != int(exit.Usage) || !strings.Contains(stderr, "--agent") || requests.Load() != 0 {
		t.Fatalf("--yes without picks = %d, %q (%d requests)", code, stderr, requests.Load())
	}

	_, stderr, code = f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--harness", "omp",
		"--skill", "pdf")
	if code != int(exit.Blocked) || f.toolRuns() != nil {
		t.Fatalf("a skill for omp = %d, %q", code, stderr)
	}
}

// TestRegistryNeedsNode: a node older than the skills CLI's engines.node is
// refused before anything is read, stored or written.
func TestRegistryNeedsNode(t *testing.T) {
	t.Parallel()

	f, requests := newRegistryFixture(t)
	writeScript(t, f.path("bin/node"), "#!/bin/sh\necho v22.19.9\n")
	before := f.snapshot()

	_, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Blocked) || !strings.Contains(stderr, ">=22.20.0") || !strings.Contains(stderr, "22.19.9") ||
		requests.Load() != 0 || len(f.ring.secrets) != 0 {
		t.Fatalf("an old node = %d, %q", code, stderr)
	}

	assertSame(t, before, f.snapshot(), "an old node")
}

// TestRegistryRefusesAnotherAgnthub: an agnthub archive without the pinned
// SHA-256 is never installed or run, and nothing is configured.
func TestRegistryRefusesAnotherAgnthub(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	for platform, asset := range f.agnthub.Assets {
		asset.ArchiveSHA256 = strings.Repeat("0", 64)
		f.agnthub.Assets[platform] = asset
	}

	_, stderr, code := f.run(testKey, "install", "registry", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "SHA-256") || f.toolRuns() != nil ||
		f.exists(".config/agnthub/config.yaml") {
		t.Fatalf("a tampered agnthub = %d, %q", code, stderr)
	}
}

// TestRegistryPicker: in a terminal the person picks from the approved
// catalogue, each entry with its source (nothing ticked), and from the
// harnesses that take it.
func TestRegistryPicker(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.ring.secrets[credentials.Service+"/registry-qa"] = testKey
	f.terminal = true
	// Catalogue: 1 reviewer, 2 greeter, 3 planner, 4 planner (other), 5
	// pdf; Enter with nothing ticked asks again. Then every harness that
	// takes skills, and yes.
	f.stdin = strings.NewReader("\n5\n\n\ny\n")

	stdout, stderr, code := f.run("", "install", "registry")
	if code != 0 || !strings.Contains(stderr, "Tick at least one") ||
		!strings.Contains(stderr, "4. [ ] agent other/agents:planner") {
		t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
	}

	want := "skills add " + f.registryURL + "/git/github.com/acme/skills.git#" + skillCommit +
		" --skill pdf --agent claude-code codex opencode pi --global --yes"
	if got := f.toolRuns(); len(got) != 1 || got[0] != want {
		t.Fatalf("tools ran %q", got)
	}
}
