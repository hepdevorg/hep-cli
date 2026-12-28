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
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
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

// writeScript writes a program at path that the test runs. A child process
// writes it: while the test process itself had it open, children other tests
// fork would inherit the descriptor until they exec, and running the program
// meanwhile fails with "text file busy".
func writeScript(t *testing.T, path, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G204: a fixed command; the path is an argument.
	command := exec.CommandContext(t.Context(), "/bin/sh", "-c", `/bin/cat > "$1" && /bin/chmod 700 "$1"`, "sh", path)
	command.Stdin = strings.NewReader(body)

	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("write %s: %v, %s", path, err, out)
	}
}

// TestProgramsRunWhileOthersStart: a fake program runs as soon as it is written,
// however many other processes the tests start meanwhile.
func TestProgramsRunWhileOthersStart(t *testing.T) {
	t.Parallel()

	var (
		stop    atomic.Bool
		started = make(chan error, 8)
		path    = filepath.Join(t.TempDir(), "program")
	)

	for range cap(started) {
		go func() {
			var err error
			for err == nil && !stop.Load() {
				err = exec.CommandContext(t.Context(), "/bin/sh", "-c", ":").Run()
			}

			started <- err
		}()
	}

	for i := range 100 {
		program := path + strconv.Itoa(i)
		writeScript(t, program, "#!/bin/sh\n")

		//nolint:gosec // G204: the program this test wrote.
		if err := exec.CommandContext(t.Context(), program).Run(); err != nil {
			t.Errorf("run %d: %v", i, err)

			break
		}
	}

	stop.Store(true)

	for range cap(started) {
		if err := <-started; err != nil {
			t.Error(err)
		}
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

// fakeRegistry is the fixture's hepos Registry: requests counts its API
// requests, reviewer is reviewer's approved commit and skill pdf's. It
// takes the key or a heps-api access token of the fixture's issuer; seen
// are the Authorization headers it got, refuseOnce answers the next
// request 401, and onRequest runs once, as the next request arrives.
type fakeRegistry struct {
	requests atomic.Int64
	reviewer atomic.Pointer[string]
	skill    atomic.Pointer[string]
	seen     atomic.Pointer[[]string]
	// moreSkills are rows of the skill listing after pdf's, each with a comma
	// before it.
	moreSkills atomic.Pointer[string]
	onRequest  atomic.Pointer[func()]
	refuseOnce atomic.Bool
}

// newRegistryFixture is a fixture with a fake hepos Registry, a fake
// agnthub release pinned by its hashes, npm (installing a fake skills CLI
// pinned by its tree hash) and node 22.21.1 on PATH, and the tools
// directory where only the test user can write.
func newRegistryFixture(t *testing.T) (*fixture, *fakeRegistry) {
	t.Helper()

	f := newFixture(t)
	skills := toolScript(t, "skills")
	writeScript(t, f.path("bin/fake-skills"), skills)
	writeScript(t, f.path("bin/npm"), fakeNPM)
	writeScript(t, f.path("bin/node"), "#!/bin/sh\necho v22.21.1\n")

	f.env = config.Source{
		"FAKE_SKILLS": f.path("bin/fake-skills"), "XDG_DATA_HOME": privateDir(t),
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.askPass", "GIT_CONFIG_VALUE_0": "",
	}

	// The tree the fake npm installs, pinned like the real one.
	tree := filepath.Join(t.TempDir(), "node_modules")
	writeScript(t, filepath.Join(tree, ".bin", "skills"), skills)
	writeScript(t, filepath.Join(tree, "skills", "package.json"), `{"version":"1.9.0"}`)

	var err error
	if f.skillsTree, err = registry.TreeHash(tree, ".package-lock.json"); err != nil {
		t.Fatal(err)
	}

	binary := toolScript(t, "agnthub")
	archive := tarGz(t, "agnthub", binary)
	archiveSum, binarySum := sha256.Sum256(archive), sha256.Sum256([]byte(binary))
	asset := "agnthub_9.9.9_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"

	fake := &fakeRegistry{}
	reviewer, skill := agentCommit, skillCommit
	fake.reviewer.Store(&reviewer)
	fake.skill.Store(&skill)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases/"+asset {
			if _, err := w.Write(archive); err != nil {
				t.Error(err)
			}

			return
		}

		fake.requests.Add(1)

		if hook := fake.onRequest.Swap(nil); hook != nil {
			(*hook)()
		}

		auth := r.Header.Get("Authorization")
		appendTo(&fake.seen, auth)

		if fake.refuseOnce.CompareAndSwap(true, false) ||
			auth != "Bearer "+testKey && !f.issuer.validAccess(auth, registryAudience) {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		more := ""
		if rows := fake.moreSkills.Load(); rows != nil {
			more = *rows
		}

		body, ok := registryCatalog(r, *fake.reviewer.Load(), *fake.skill.Load(), more)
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

	return f, fake
}

// registryCatalog answers the fake Registry: two pages of agents (planner
// in two sources; greeter's latest pending, its newest approved version in
// its detail; draft's current not approved), one skill and moreSkills.
func registryCatalog(r *http.Request, reviewer, skill, moreSkills string) (string, bool) {
	switch {
	case r.URL.Path == "/v1/agents" && r.URL.Query().Get("before") == "":
		return `{"agents":[` + catalogEntry("", "reviewer", "approved", "acme/agents", reviewer) + `,` +
			catalogEntry(greeterID, "greeter", "pending", "acme/agents", strings.Repeat("1", 40)) + `,` +
			catalogEntry("01a213e2-968d-70e8-9e6b-000000000000", "draft", "pending", "acme/agents", agentCommit) +
			`],"next":"c1"}`, true
	case r.URL.Path == "/v1/agents" && r.URL.Query().Get("before") == "c1":
		return `{"agents":[` + catalogEntry("", "planner", "approved", "acme/agents", agentCommit) + `,` +
			catalogEntry("", "planner", "approved", "other/agents", agentCommit) + `],"next":null}`, true
	case r.URL.Path == "/v1/agents/"+greeterID:
		return `{"current":{"commit":"` + greeterCommit + `","state":"approved","description":"Greets"}}`, true
	case r.URL.Path == "/v1/agents/01a213e2-968d-70e8-9e6b-000000000000":
		return `{"current":{"commit":"` + agentCommit + `","state":"pending"}}`, true
	case r.URL.Path == "/v1/skills":
		return `{"skills":[` + catalogEntry("", "pdf", "approved", "acme/skills", skill) + moreSkills +
			`],"next":null}`, true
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

// addArtifacts runs `hep skills add` with the --agent names in args as
// subagents, then with the --skill ones, each with the other args, until one
// fails.
func (f *fixture) addArtifacts(stdin string, args ...string) (stdout, stderr string, code int) {
	f.t.Helper()

	var agents, skills, flags []string

	into := &flags

	for _, arg := range args {
		switch arg {
		case "--agent":
			into = &agents
		case "--skill":
			into = &skills
		default:
			*into = append(*into, arg)
			into = &flags
		}
	}

	subagents := make([]string, len(agents))
	for i, name := range agents {
		subagents[i] = "--subagent=" + name
	}

	for _, names := range [][]string{subagents, skills} {
		if len(names) == 0 || code != 0 {
			continue
		}

		var out, errs string

		out, errs, code = f.run(stdin, slices.Concat([]string{"skills", "add"}, names, flags)...)
		stdout, stderr = stdout+out, stderr+errs
	}

	return stdout, stderr, code
}

func (f *fixture) mustAdd(stdin string, args ...string) {
	f.t.Helper()

	if stdout, stderr, code := f.addArtifacts(stdin, args...); code != 0 {
		f.t.Fatalf("add %q = %d, %q, %q", args, code, stdout, stderr)
	}
}

// installRegistryKey is addArtifacts with --auth key.
func (f *fixture) installRegistryKey(stdin string, args ...string) (string, string, int) {
	return f.addArtifacts(stdin, append([]string{"--auth", "key"}, args...)...)
}

// toolRuns is what the fake tools ran, one command per line, without
// agnthub's plans.
func (f *fixture) toolRuns() []string {
	if !f.exists("tools.log") {
		return nil
	}

	var runs []string

	for _, line := range strings.Split(strings.TrimSpace(f.read("tools.log")), "\n") {
		if !strings.HasSuffix(line, " --diff --json") {
			runs = append(runs, line)
		}
	}

	return runs
}

// registryPackages are the receipts hep records.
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
// needs), has agnthub plan each agent, runs each tool at the newest
// approved commit with git fetching only from the Registry and the key only
// in git's environment, records receipts of what it verified (the skill's
// copy apart) and the dependencies agnthub added, and removes all of it:
// agents by agnthub's key, the skill's link and copy by hep itself, never
// through `skills remove`.
func TestRegistryInstallAndUninstall(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.write(".config/agnthub/config.yaml", "apiKey: mine\n")
	before := f.snapshot()

	agents := []string{
		"--yes", "--agent", "github.com/acme/agents:reviewer", "--agent", "greeter", "--harness", "omp,claude-code",
	}
	skill := []string{"--yes", "--skill", "pdf", "--harness", "omp,claude-code,pi"}

	stdout, stderr, code := f.installRegistryKey(testKey, append([]string{"--key-stdin"}, agents...)...)
	if code != 0 {
		t.Fatalf("add agents = %d, %q, %q", code, stdout, stderr)
	}

	out, errs, code := f.installRegistryKey("", skill...)
	if stdout, stderr = stdout+out, stderr+errs; code != 0 {
		t.Fatalf("add pdf = %d, %q, %q", code, stdout, stderr)
	}

	git := f.registryURL + "/git"

	want := []string{
		"agnthub add " + git + "/github.com/acme/agents.git#" + agentCommit +
			" --agent reviewer --harness omp --harness claude --extra omp.profile=default --global --yes",
		"agnthub add " + git + "/github.com/acme/agents.git#" + greeterCommit +
			" --agent greeter --harness omp --harness claude --extra omp.profile=default --global --yes",
		"skills add " + git + "/github.com/acme/skills.git#" + skillCommit +
			" --skill pdf --agent universal claude-code pi --global --yes",
	}
	if got := f.toolRuns(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tools ran %q, want %q", got, want)
	}

	if !strings.Contains(f.read("tools.log"), "agnthub add "+git+"/github.com/acme/agents.git#"+agentCommit+
		" --agent reviewer --harness omp --harness claude --extra omp.profile=default --global --diff --json") {
		t.Fatalf("agnthub did not plan first:\n%s", f.read("tools.log"))
	}

	// Git reads only hep's settings (the user's GIT_CONFIG_* are dropped) and
	// fetches only from the Registry (every URL scheme rewritten there, its
	// own kept), never prompting, asking, following a redirect or updating a
	// submodule, with the key only as the header for that origin. The key is
	// never an argument or output.
	url := "|url." + git + "/.insteadOf="
	env := "count=10|prompt=0|protocol=https|askpass=|skills=" + git + "/skills-sh|track=1" + url + "https://" +
		url + "http://" + url + "git://" + url + "ssh://" + url + "file://" + url + git + "/|http." + git +
		"/.followRedirects=false|credential." + git + "/.helper=|submodule.active=:(exclude,top)*|http." + git +
		"/.extraHeader=Authorization: Bearer " + testKey

	if got := f.read("tools.env"); got != strings.Repeat(env+"\n", 5) {
		t.Fatalf("tool environment:\n%s\nwant:\n%s", got, env)
	}

	// Two pages of agents, two details (greeter's latest is pending, draft
	// was never approved), and the page of skills twice: for greeter's too.
	if strings.Contains(f.read("tools.log")+stdout+stderr, testKey) || fake.requests.Load() != 6 {
		t.Fatalf("key on an argument or output, or %d Registry requests", fake.requests.Load())
	}

	if f.ring.secrets[credentials.Service+"/registry-qa.hep.dev"] != testKey {
		t.Fatal("the Registry's key is not stored as registry-qa")
	}

	wantConfig := "apiKey: mine\nskillInstaller:\n  executable: " +
		filepath.Join(f.env["XDG_DATA_HOME"], "hep/tools/skill-installer") + "\n  args:\n    - " + git +
		"\n    - add\n    - \"{source}\"\n    - \"--skill\"\n    - \"{skill}\"\n    - \"--agent\"\n" +
		"    - \"{target}\"\n    - \"--yes\"\n  projectArgs: []\n  globalArgs:\n    - \"--global\"\n"
	if got := f.read(".config/agnthub/config.yaml"); got != wantConfig {
		t.Fatalf("agnthub config:\n%s\nwant:\n%s", got, wantConfig)
	}

	// Agents in two harnesses, two dependency placements, the skill's
	// copy and its three harnesses.
	packages := f.registryPackages()
	if len(packages) != 10 {
		t.Fatalf("recorded %+v", packages)
	}

	for _, p := range packages {
		if p.Pending || p.Kind == registry.KindAgent && !strings.HasPrefix(p.Hash, "sha256:") ||
			p.Kind == gateway.PackageSkillCopy && p.Hash == "" {
			t.Fatalf("not verified: %+v", p)
		}
	}

	// A re-run finds everything installed at the approved commits.
	state := func() string {
		return f.read("tools.log") + f.read(".config/hep/gateway/install.json") + f.read(".agents/.skill-lock.json") +
			f.read(".config/agnthub/global-lock.json") + f.read(".config/agnthub/config.yaml")
	}
	installed := state()

	for _, again := range [][]string{agents, skill} {
		stdout, stderr, code = f.installRegistryKey("", again...)
		if code != 0 || strings.Count(stdout, "already up to date") != (len(again)-3)/2 {
			t.Fatalf("add %q again = %d, %q, %q", again, code, stdout, stderr)
		}
	}

	if state() != installed {
		t.Fatal("adding twice changed something")
	}

	// Pi reads the copy, which stays for omp and Claude Code.
	if _, stderr, code = f.run("", "uninstall", "--yes", "--harness", "pi"); code != 0 ||
		!f.exists(".agents/skills/pdf") || len(f.registryPackages()) != 9 {
		t.Fatalf("uninstall --harness pi = %d, %q", code, stderr)
	}

	if _, stderr, code = f.run("", "uninstall", "--yes"); code != 0 {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	runs := f.toolRuns()
	wantRemoval := []string{
		"agnthub remove --harness omp --harness claude --extra omp.profile=default --global --yes -- git:" + git +
			"/github.com/acme/agents.git::reviewer",
		"agnthub remove --harness omp --harness claude --extra omp.profile=default --global --yes -- git:" + git +
			"/github.com/acme/agents.git::greeter",
		"agnthub remove --clean-dependencies --global --yes -- fixture-greeter",
	}
	// Taking the skill out of Pi ran no tool: no agent went.
	if got := runs[3:]; strings.Join(got, "\n") != strings.Join(wantRemoval, "\n") {
		t.Fatalf("uninstall ran %q, want %q", got, wantRemoval)
	}

	after := f.snapshot()

	// agnthub's lock and ownership records stay, empty.
	for rel := range after {
		if strings.HasPrefix(rel, "tools.") || rel == ".config/hep/gateway/install.json" ||
			strings.HasSuffix(rel, "-lock.json") || rel == ".local/state/agnthub/installations.json" {
			delete(after, rel)
		}
	}

	assertSame(t, before, after, "uninstall")

	if lock := f.read(".agents/.skill-lock.json"); strings.Contains(lock, "pdf") {
		t.Fatalf("the skills CLI's lock keeps pdf:\n%s", lock)
	}

	if stdout, _, _ = f.run(
		"",
		"status",
	); !strings.Contains(
		stdout,
		"`hep skills --env qa` adds the skills and subagents",
	) {
		t.Fatalf("status after uninstall:\n%s", stdout)
	}
}

// TestRegistryUpgradesEveryPlacement: a newer approved commit goes to every
// harness hep installed the agent into, also those not picked now.
func TestRegistryUpgradesEveryPlacement(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	newer := strings.Repeat("3", 40)
	fake.reviewer.Store(&newer)

	if _, stderr, code := f.installRegistryKey("", "--yes", "--agent", "reviewer", "--harness",
		"claude-code"); code != 0 {
		t.Fatalf("upgrade = %d, %q", code, stderr)
	}

	runs := f.toolRuns()
	if runs[len(runs)-1] != "agnthub add "+f.registryURL+"/git/github.com/acme/agents.git#"+newer+
		" --agent reviewer --harness claude --harness omp --extra omp.profile=default --global --yes" {
		t.Fatalf("upgrade ran %q", runs)
	}

	for _, p := range f.registryPackages() {
		if p.Commit != newer {
			t.Fatalf("not upgraded: %+v", p)
		}
	}
}

// TestRegistryRefusesWhatItDoesNotOwn: nothing is installed over a skill
// copy, a Claude Code skill or an agent file hep did not place, a name the
// tools' locks have from another source, or two picks with one destination;
// and an install changed outside hep is never removed.
func TestRegistryRefusesWhatItDoesNotOwn(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		setup func(f *fixture)
		args  []string
		code  exit.Code
		want  string
	}{
		{
			func(f *fixture) { f.write(".agents/skills/pdf/SKILL.md", "mine\n") },
			[]string{"--skill", "pdf"},
			exit.Conflict, ".agents/skills/pdf exists and is not what hep installed",
		},
		{
			func(f *fixture) { f.write(".claude/skills/pdf/SKILL.md", "mine\n") },
			[]string{"--skill", "pdf"},
			exit.Conflict, ".claude/skills/pdf exists and is not what hep installed",
		},
		{
			func(f *fixture) { f.write(".claude/agents/reviewer.md", "mine\n") },
			[]string{"--agent", "reviewer"},
			exit.Conflict, "existing file is not managed by agnthub",
		},
		{
			func(f *fixture) {
				f.write(".agents/.skill-lock.json", `{"version":3,"skills":{"pdf":{"sourceUrl":"https://x/y.git",`+
					`"sourceType":"git","commit":"`+skillCommit+`"}}}`)
			},
			[]string{"--skill", "pdf"},
			exit.Conflict, "is installed from https://x/y.git",
		},
		{
			func(f *fixture) {
				f.write(".config/agnthub/global-lock.json", `{"version":1,"agents":[{"source":{"kind":"github",`+
					`"locator":"x/agents","revision":"`+agentCommit+`"},"agent":"reviewer","origin":"direct"}]}`)
			},
			[]string{"--agent", "reviewer"},
			exit.Conflict, "installed from x/agents",
		},
		{
			func(*fixture) {},
			[]string{"--agent", "acme/agents:planner", "--agent", "other/agents:planner"},
			exit.Usage, "would install to the same place",
		},
	} {
		f, _ := newRegistryFixture(t)
		c.setup(f)

		_, stderr, code := f.installRegistryKey(testKey,
			append([]string{"--key-stdin", "--yes", "--harness", "claude-code"}, c.args...)...)
		if code != int(c.code) || !strings.Contains(stderr, c.want) || f.toolRuns() != nil ||
			f.exists(".config/agnthub/config.yaml") {
			t.Fatalf("%v = %d, %q", c.args, code, stderr)
		}
	}

	f, _ := newRegistryFixture(t)
	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	// Unchanged, it is current: running again runs no tool.
	runs := len(f.toolRuns())
	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "claude-code"); code != 0 || len(f.toolRuns()) != runs {
		t.Fatalf("rerun = %d, %q, %v", code, stderr, f.toolRuns())
	}

	// For Claude Code alone the skills CLI makes no shared copy. The skill was
	// updated outside hep: uninstall keeps it and its receipt.
	original := f.read(".agents/.skill-lock.json")
	f.write(".agents/.skill-lock.json", strings.Replace(original, skillCommit, strings.Repeat("2", 40), 1))

	_, stderr, code := f.run("", "uninstall", "--yes")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "not what hep installed") ||
		len(f.registryPackages()) != 1 || !f.exists(".claude/skills/pdf") || f.exists(".agents/skills/pdf") {
		t.Fatalf("uninstall of a changed skill = %d, %q", code, stderr)
	}

	f.write(".agents/.skill-lock.json", original)

	// A lock hep cannot rewrite keeps the receipt, so uninstall retries.
	if err := os.Chmod(f.path(".agents"), 0o500); err != nil { //nolint:gosec // G302: a directory hep may not write.
		t.Fatal(err)
	}

	if _, stderr, code = f.run("", "uninstall", "--yes"); code != int(exit.Blocked) ||
		f.exists(".claude/skills/pdf") || len(f.registryPackages()) != 1 {
		t.Fatalf("uninstall with a read-only lock = %d, %q", code, stderr)
	}

	if err := os.Chmod(f.path(".agents"), 0o700); err != nil { //nolint:gosec // G302: a directory, as it was.
		t.Fatal(err)
	}

	if _, stderr, code = f.run("", "uninstall", "--yes"); code != 0 || len(f.registryPackages()) != 0 ||
		strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}
}

// TestRegistryRecordsOnlyWhatToolsPlaced: a tool that reports success but
// places nothing leaves no receipt.
func TestRegistryRecordsOnlyWhatToolsPlaced(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["FAKE_AGNTHUB_PLACES_NOTHING"] = "1"

	_, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Failure) || !strings.Contains(stderr, "did not place it") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if packages := f.registryPackages(); len(packages) != 0 {
		t.Fatalf("recorded %+v", packages)
	}

	if _, stderr, code = f.run("", "uninstall", "--yes"); code != 0 ||
		f.exists(".config/agnthub/config.yaml") {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}
}

// TestRegistryCleansUpAfterAFailedRun: what agnthub installed before it
// failed is recorded, the dependency too, and uninstall removes it.
func TestRegistryCleansUpAfterAFailedRun(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["FAKE_AGNTHUB_FAILS"] = "1"

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "greeter",
		"--harness", "omp"); code != int(exit.Failure) {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	packages := f.registryPackages()
	if len(packages) != 2 || packages[1].Kind != gateway.PackageDependency {
		t.Fatalf("recorded %+v", packages)
	}

	delete(f.env, "FAKE_AGNTHUB_FAILS")

	if _, stderr, code := f.run("", "uninstall", "--yes"); code != 0 ||
		f.exists(".agents/skills/fixture-greeter") || f.exists(".omp/agent/agents/greeter.md") {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}
}

// TestRegistryRefusesShorthandDependency: a dependency agnthub would hand
// to the skills CLI as a GitHub shorthand, which it resolves through
// GitHub's API past the Registry, refuses the install before any tool runs.
func TestRegistryRefusesShorthandDependency(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["FAKE_AGNTHUB_SHORTHAND_DEP"] = "1"

	_, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "greeter",
		"--harness", "omp")
	if code != int(exit.Conflict) ||
		!strings.Contains(stderr, "skill fixture-greeter from acme/skills#v1, not a Registry URL") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if f.exists(".omp/agent/agents/greeter.md") || len(f.registryPackages()) != 0 {
		t.Fatal("refused install changed something")
	}
}

// TestRegistryChecksTheSourceTheInstallerGets: a dependency's source is the
// one agnthub hands the skill installer, not an argument of the installer's
// own: a custom installer naming a Registry URL after "add" does not pass a
// shorthand source, which the pinned installer would get after hep
// configures it.
func TestRegistryChecksTheSourceTheInstallerGets(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["FAKE_AGNTHUB_SHORTHAND_DEP"] = "1"
	f.write(".config/agnthub/config.yaml", "skillInstaller:\n  executable: skills\n  args: [add, \""+
		f.registryURL+"/git/github.com/acme/skills.git\", --from, \"{source}\", --skill, \"{skill}\"]\n"+
		"  projectArgs: []\n  globalArgs: [--global]\n")

	_, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "greeter",
		"--harness", "omp")
	if code != int(exit.Conflict) ||
		!strings.Contains(stderr, "skill fixture-greeter from acme/skills#v1, not a Registry URL") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if f.exists(".omp/agent/agents/greeter.md") || len(f.registryPackages()) != 0 {
		t.Fatal("refused install changed something")
	}
}

// TestRegistryChecksSkillSourcesAsTheyInstall: a dependency agnthub
// resolves to a shorthand only as it installs (its plan named the
// Registry) never reaches the skills CLI: hep's skill installer refuses it.
func TestRegistryChecksSkillSourcesAsTheyInstall(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["FAKE_AGNTHUB_RUNS_INSTALLER"], f.env["FAKE_AGNTHUB_RESOLVES_SHORTHAND"] = "1", "1"

	_, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "greeter",
		"--harness", "omp")
	if code == 0 || strings.Contains(f.read("tools.log"), "skills add acme/skills") ||
		!strings.Contains(stderr, "not a URL at the Registry") {
		t.Fatalf("install = %d, %q\n%s", code, stderr, f.read("tools.log"))
	}
}

// TestRegistryInstallsWithBracesInItsDataHome: hep's skill installer finds
// the pinned skills CLI beside it, so a data directory whose path has
// braces is no placeholder in agnthub's installer arguments, and the
// installer runs the skills CLI for a Registry source.
func TestRegistryInstallsWithBracesInItsDataHome(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["XDG_DATA_HOME"] = filepath.Join(f.env["XDG_DATA_HOME"], "data{work}")
	f.env["FAKE_AGNTHUB_RUNS_INSTALLER"] = "1"

	_, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "greeter",
		"--harness", "omp")
	if code != 0 || !strings.Contains(f.read("tools.log"), "skills add "+f.registryURL+
		"/git/github.com/acme/skills.git#"+skillCommit+" --skill fixture-greeter --agent universal --yes --global") {
		t.Fatalf("install = %d, %q\n%s", code, stderr, f.read("tools.log"))
	}
}

// TestRegistryUninstallsAPartialUpgrade: an upgrade that adds Codex at a
// newer commit but leaves Claude Code's own copy at the older one keeps
// Claude Code's receipt there; uninstalling Claude Code still removes it,
// and the rest after.
func TestRegistryUninstallsAPartialUpgrade(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	newer := strings.Repeat("4", 40)
	fake.skill.Store(&newer)

	f.env["FAKE_SKILLS_KEEPS_COPIES"] = "1"

	_, stderr, code := f.installRegistryKey("", "--yes", "--skill", "pdf", "--harness", "codex")
	if code != int(exit.Failure) || !strings.Contains(stderr, "did not place it for Claude Code") {
		t.Fatalf("upgrade = %d, %q", code, stderr)
	}

	if _, stderr, code = f.run("", "uninstall", "--yes", "--harness", "claude-code"); code != 0 ||
		f.exists(".claude/skills/pdf") || !f.exists(".agents/skills/pdf") {
		t.Fatalf("uninstall --harness claude-code = %d, %q", code, stderr)
	}

	if _, stderr, code = f.run("", "uninstall", "--yes"); code != 0 || f.exists(".agents/skills/pdf") ||
		len(f.registryPackages()) != 0 || strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}
}

// TestRegistryOwnsASkillThroughLinkedClaudeSkills: with ~/.claude/skills
// linked to ~/.agents/skills, Claude Code's own copy is the shared one: a
// harness added later takes it over, and uninstalling Claude Code alone
// leaves it to the other harness.
func TestRegistryOwnsASkillThroughLinkedClaudeSkills(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)

	if err := os.MkdirAll(f.path(".agents/skills"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(f.path(".claude"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(f.path(".agents/skills"), f.path(".claude/skills")); err != nil {
		t.Fatal(err)
	}

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if _, stderr, code := f.installRegistryKey("", "--yes", "--skill", "pdf", "--harness",
		"codex"); code != 0 {
		t.Fatalf("adding Codex = %d, %q", code, stderr)
	}

	if _, stderr, code := f.run("", "uninstall", "--yes", "--harness", "claude-code"); code != 0 ||
		!f.exists(".agents/skills/pdf/SKILL.md") {
		t.Fatalf("uninstall --harness claude-code = %d, %q", code, stderr)
	}

	if _, stderr, code := f.run("", "uninstall", "--yes"); code != 0 || f.exists(".agents/skills/pdf") ||
		len(f.registryPackages()) != 0 || strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}
}

// TestRegistryKeepsAPendingPathItCannotProve: a run adding Claude Code to a
// skill Codex has at the same commit keeps the verified receipts as they
// are while its tool runs; stopped there, what you put at Claude Code's
// path later stays, as the lock entry is Codex's install's, not the run's.
func TestRegistryKeepsAPendingPathItCannotProve(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "codex"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	// hep stops as the tool runs: its receipts are what the tool saw.
	stopAsToolRuns(t, f, true, "--skill", "pdf", "--harness", "claude-code")

	for _, p := range f.registryPackages() {
		if p.Pending != (p.Harness == "claude-code") {
			t.Fatalf("while the tool runs: %+v", f.registryPackages())
		}
	}

	f.write(".claude/skills/pdf/SKILL.md", "mine\n")

	_, stderr, code := f.run("", "uninstall", "--yes")
	if code != int(exit.Blocked) || !f.exists(".claude/skills/pdf/SKILL.md") ||
		f.read(".claude/skills/pdf/SKILL.md") != "mine\n" {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}
}

// TestRegistryUninstallsAFailedUpgradeThroughLinkedClaudeSkills: with
// ~/.claude/skills linked to ~/.agents/skills, an upgrade adding Codex that
// fails before placing anything leaves Claude Code's verified copy owning
// the shared path; uninstall removes it and its lock entry.
func TestRegistryUninstallsAFailedUpgradeThroughLinkedClaudeSkills(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)

	if err := os.MkdirAll(f.path(".agents/skills"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(f.path(".claude"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(f.path(".agents/skills"), f.path(".claude/skills")); err != nil {
		t.Fatal(err)
	}

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	newer := strings.Repeat("4", 40)
	fake.skill.Store(&newer)

	f.env["FAKE_SKILLS_FAILS"] = "1"

	if _, stderr, code := f.installRegistryKey("", "--yes", "--skill", "pdf", "--harness",
		"codex"); code == 0 {
		t.Fatalf("upgrade = %d, %q", code, stderr)
	}

	delete(f.env, "FAKE_SKILLS_FAILS")

	if _, stderr, code := f.run("", "uninstall", "--yes"); code != 0 || f.exists(".agents/skills/pdf") ||
		len(f.registryPackages()) != 0 || strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
		t.Fatalf("uninstall = %d, %q, %+v", code, stderr, f.registryPackages())
	}
}

// TestRegistryKeepsACopyReceiptUntilItsLockEntryGoes: a shared copy removed
// while its lock entry could not be keeps its receipt, so a later uninstall
// removes the entry.
func TestRegistryKeepsACopyReceiptUntilItsLockEntryGoes(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "pi"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	// The lock's directory hep cannot write; the copy's it can.
	if err := os.Chmod(f.path(".agents"), 0o500); err != nil { //nolint:gosec // G302: a directory hep may not write.
		t.Fatal(err)
	}

	_, stderr, code := f.run("", "uninstall", "--yes")
	if code != int(exit.Blocked) || f.exists(".agents/skills/pdf") || len(f.registryPackages()) != 1 {
		t.Fatalf("uninstall with a read-only lock = %d, %q, %+v", code, stderr, f.registryPackages())
	}

	if err := os.Chmod(f.path(".agents"), 0o700); err != nil { //nolint:gosec // G302: a directory, as it was.
		t.Fatal(err)
	}

	if _, stderr, code = f.run("", "uninstall", "--yes"); code != 0 || len(f.registryPackages()) != 0 ||
		strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}
}

// stopAsToolRuns installs with args (the skills CLI failing at once with
// fail), then leaves hep's receipts as each tool saw them as it started, as
// when hep stops there.
func stopAsToolRuns(t *testing.T, f *fixture, fail bool, args ...string) {
	t.Helper()

	f.env["FAKE_RECEIPTS"] = f.path("receipts.json")
	if fail {
		f.env["FAKE_SKILLS_FAILS"] = "1"
	}

	if _, stderr, code := f.installRegistryKey("", append([]string{"--yes"}, args...)...); (code == 0) == fail {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	delete(f.env, "FAKE_RECEIPTS")
	delete(f.env, "FAKE_SKILLS_FAILS")
	f.write(".config/hep/gateway/install.json", f.read("receipts.json"))
}

// TestRegistryPendingCopyNeedsItsOwnEvidence: a run adding Codex at the
// commit Claude Code alone has stops before the shared copy exists; a
// different skill you put there later stays through every uninstall, as
// the pending copy carries the tree hep verified, not just the lock entry
// Claude Code's install left.
func TestRegistryPendingCopyNeedsItsOwnEvidence(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	stopAsToolRuns(t, f, true, "--skill", "pdf", "--harness", "codex")
	f.write(".agents/skills/pdf/SKILL.md", "mine\n")

	for range 2 {
		_, stderr, code := f.run("", "uninstall", "--yes")
		if code != int(exit.Blocked) || f.read(".agents/skills/pdf/SKILL.md") != "mine\n" {
			t.Fatalf("uninstall = %d, %q", code, stderr)
		}
	}

	if f.exists(".claude/skills/pdf") {
		t.Fatal("Claude Code's verified copy stays")
	}
}

// TestRegistryUninstallsAnUpgradeStoppedBeforeItsTool: an upgrade that
// stops before its tool changed anything leaves the earlier verified
// receipts standing, so uninstall removes them.
func TestRegistryUninstallsAnUpgradeStoppedBeforeItsTool(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "pi"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	newer := strings.Repeat("4", 40)
	fake.skill.Store(&newer)
	stopAsToolRuns(t, f, true, "--skill", "pdf", "--harness", "pi")

	if _, stderr, code := f.run("", "uninstall", "--yes"); code != 0 || f.exists(".agents/skills/pdf") ||
		len(f.registryPackages()) != 0 || strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
		t.Fatalf("uninstall = %d, %q, %+v", code, stderr, f.registryPackages())
	}
}

// TestRegistryRetriesAStoppedRun: install takes up again where hep stopped:
// after agnthub or the skills CLI placed an entry (what the tool's lock
// records at the pending commit is hep's), and before the tool of an
// upgrade ran (the earlier verified receipts stand). What the skills CLI
// left before its lock named it, hep cannot tell is its own: you remove it.
func TestRegistryRetriesAStoppedRun(t *testing.T) {
	t.Parallel()

	retry := func(f *fixture, args ...string) {
		t.Helper()

		args = append([]string{"--yes"}, args...)
		if _, stderr, code := f.installRegistryKey("", args...); code != 0 {
			t.Fatalf("retry %v = %d, %q", args, code, stderr)
		}

		for _, p := range f.registryPackages() {
			if p.Pending {
				t.Fatalf("after the retry: %+v", f.registryPackages())
			}
		}
	}

	for _, c := range []struct {
		first, stopped []string
	}{
		{[]string{"--agent", "reviewer", "--harness", "omp"}, []string{"--skill", "pdf", "--harness", "pi"}},
		{[]string{"--skill", "pdf", "--harness", "pi"}, []string{"--agent", "reviewer", "--harness", "omp"}},
	} {
		f, _ := newRegistryFixture(t)

		if _, stderr, code := f.installRegistryKey(testKey, append([]string{"--key-stdin", "--yes"},
			c.first...)...); code != 0 {
			t.Fatalf("install = %d, %q", code, stderr)
		}

		stopAsToolRuns(t, f, false, c.stopped...)
		retry(f, c.stopped...)
	}

	f, fake := newRegistryFixture(t)
	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "pi"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	newer := strings.Repeat("4", 40)
	fake.skill.Store(&newer)
	stopAsToolRuns(t, f, true, "--skill", "pdf", "--harness", "pi")
	retry(f, "--skill", "pdf", "--harness", "pi")

	f, _ = newRegistryFixture(t)
	f.env["FAKE_SKILLS_INTERRUPTED"] = "1"

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "pi"); code == 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	delete(f.env, "FAKE_SKILLS_INTERRUPTED")

	_, stderr, code := f.installRegistryKey("", "--yes", "--skill", "pdf", "--harness", "pi")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "remove it if you did not put it there") {
		t.Fatalf("retry over a copy the skills CLI left = %d, %q", code, stderr)
	}

	if err := os.RemoveAll(f.path(".agents/skills/pdf")); err != nil {
		t.Fatal(err)
	}

	retry(f, "--skill", "pdf", "--harness", "pi")
}

// TestRegistryNeverTakesALinkAtTheCopy: a symlink you put at the skill's
// copy path is never hep's copy, whose receipt is verified or pending:
// install refuses to replace it and uninstall keeps it, and what it links
// to stays as it is.
func TestRegistryNeverTakesALinkAtTheCopy(t *testing.T) {
	t.Parallel()

	mine := func(f *fixture) {
		t.Helper()

		f.write("work/pdf/SKILL.md", "mine\n")

		if err := os.RemoveAll(f.path(".agents/skills/pdf")); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(f.path("work/pdf"), f.path(".agents/skills/pdf")); err != nil {
			t.Fatal(err)
		}
	}

	refused := func(f *fixture) {
		t.Helper()

		_, stderr, code := f.installRegistryKey("", "--yes", "--skill", "pdf", "--harness", "pi")
		if code != int(exit.Conflict) || f.read("work/pdf/SKILL.md") != "mine\n" {
			t.Fatalf("install over your link = %d, %q", code, stderr)
		}

		_, stderr, code = f.run("", "uninstall", "--yes")
		if code != int(exit.Blocked) || !registry.LinksTo(f.path(".agents/skills/pdf"), f.path("work/pdf")) ||
			f.read("work/pdf/SKILL.md") != "mine\n" {
			t.Fatalf("uninstall with your link = %d, %q", code, stderr)
		}
	}

	// Verified, then a newer commit to upgrade to.
	f, fake := newRegistryFixture(t)
	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "pi"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	mine(f)

	newer := strings.Repeat("4", 40)
	fake.skill.Store(&newer)
	refused(f)

	// Pending: hep stopped after the skills CLI placed it.
	f, _ = newRegistryFixture(t)
	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	stopAsToolRuns(t, f, false, "--skill", "pdf", "--harness", "pi")
	mine(f)
	refused(f)
}

// TestRegistryUninstallKeepsAnInterruptedSkill: a skill whose install
// stopped before hep verified it is removed only once the skills CLI's lock
// names it from the Registry at hep's commit; until then what is there
// stays, and so do its receipts.
func TestRegistryUninstallKeepsAnInterruptedSkill(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["FAKE_SKILLS_INTERRUPTED"] = "1"

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "claude-code,pi"); code == 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	delete(f.env, "FAKE_SKILLS_INTERRUPTED")

	_, stderr, code := f.run("", "uninstall", "--yes")
	if code != int(exit.Blocked) || strings.Contains(stderr, "removed") || !f.exists(".agents/skills/pdf") ||
		!f.exists(".claude/skills/pdf") || len(f.registryPackages()) != 2 {
		t.Fatalf("uninstall without the lock entry = %d, %q, %+v", code, stderr, f.registryPackages())
	}

	git := f.registryURL + "/git/github.com/acme/skills.git"
	f.write(".agents/.skill-lock.json", `{"version":3,"skills":{"pdf":{"source":"`+git+`","sourceUrl":"`+git+
		`","sourceType":"git","commit":"`+skillCommit+`"}}}`)

	if _, stderr, code = f.run("", "uninstall", "--yes"); code != 0 || f.exists(".agents/skills/pdf") ||
		registry.Exists(f.path(".claude/skills/pdf")) || len(f.registryPackages()) != 0 ||
		strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}
}

// TestRegistryRemovesWhatCameFromElsewhere: an entry the tools added from
// outside the Registry fails the install and is removed.
func TestRegistryRemovesWhatCameFromElsewhere(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["FAKE_AGNTHUB_FOREIGN"] = "1"

	_, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "local:/tmp/agents::helper") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	runs := f.toolRuns()
	if runs[len(runs)-1] != "agnthub remove --global --yes -- local:/tmp/agents::helper" ||
		strings.Contains(f.read(".config/agnthub/global-lock.json"), "helper") {
		t.Fatalf("the foreign agent stays: %q", runs)
	}
}

// TestRegistryNames: a name several sources have is refused bare and
// accepted qualified by its repository's exact path; a version whose latest
// is pending installs at its newest approved commit; a current version
// that is not approved is never installed; an unknown name is not echoed.
func TestRegistryNames(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)

	_, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--dry-run", "--agent", "planner",
		"--harness", "omp")
	if code != int(exit.Usage) || !strings.Contains(stderr, "github.com/acme/agents:planner") ||
		!strings.Contains(stderr, "github.com/other/agents:planner") {
		t.Fatalf("an ambiguous name = %d, %q", code, stderr)
	}

	stdout, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--dry-run", "--agent",
		"github.com/other/agents:planner", "--agent", "greeter", "--harness", "omp")
	if code != 0 || !strings.Contains(stdout, "/github.com/other/agents.git#"+agentCommit+" --agent planner") ||
		!strings.Contains(stdout, "agents.git#"+greeterCommit+" --agent greeter") {
		t.Fatalf("qualified = %d, %q, %q", code, stdout, stderr)
	}

	_, stderr, code = f.installRegistryKey(testKey, "--key-stdin", "--yes", "--harness", "omp", "--agent", "draft")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "The agent draft is not approved yet") ||
		f.toolRuns() != nil {
		t.Fatalf("a version waiting for approval = %d, %q", code, stderr)
	}

	for selector, want := range map[string]exit.Code{
		"x/other/agents:planner": exit.NotFound, "nosuchagent": exit.NotFound, "hep_pastedbymistake": exit.Usage,
	} {
		_, stderr, code = f.installRegistryKey(testKey, "--key-stdin", "--yes", "--harness", "omp",
			"--agent", selector)
		if code != int(want) || strings.Contains(stderr, selector) || f.toolRuns() != nil {
			t.Fatalf("%s = %d, %q", selector, code, stderr)
		}
	}

	if fake.requests.Load() == 0 {
		t.Fatal("no Registry request")
	}
}

// TestRegistryNeedsNode: a node older than the skills CLI's engines.node is
// refused before anything is read, stored or written.
func TestRegistryNeedsNode(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	writeScript(t, f.path("bin/node"), "#!/bin/sh\necho v22.19.9\n")
	before := f.snapshot()

	_, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Blocked) || !strings.Contains(stderr, ">=22.20.0") || !strings.Contains(stderr, "22.19.9") ||
		fake.requests.Load() != 0 || len(f.ring.secrets) != 0 {
		t.Fatalf("an old node = %d, %q", code, stderr)
	}

	assertSame(t, before, f.snapshot(), "an old node")
}

// TestRegistryRefusesAnotherTool: an agnthub archive without the pinned
// SHA-256, or a skills CLI whose files are not the pinned ones, is never
// run, and nothing is configured.
func TestRegistryRefusesAnotherTool(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	for platform, asset := range f.agnthub.Assets {
		asset.ArchiveSHA256 = strings.Repeat("0", 64)
		f.agnthub.Assets[platform] = asset
	}

	_, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "SHA-256") || f.toolRuns() != nil ||
		f.exists(".config/agnthub/config.yaml") {
		t.Fatalf("a tampered agnthub = %d, %q", code, stderr)
	}

	f, _ = newRegistryFixture(t)
	f.skillsTree = strings.Repeat("0", 64)

	_, stderr, code = f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf",
		"--harness", "claude-code")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "exactly the files hep pins") || f.toolRuns() != nil {
		t.Fatalf("another skills CLI = %d, %q", code, stderr)
	}
}
