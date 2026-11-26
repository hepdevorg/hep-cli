package cli_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// ompExtension is the Gateway extension's entry in an omp agent directory.
const ompExtension = "extensions/hepos-gateway-hep-qa/index.ts"

// withOMPProfiles gives the fixture omp profiles work and home besides the
// default one, and a directory omp would refuse as a profile.
func (f *fixture) withOMPProfiles() {
	f.t.Helper()

	for _, dir := range []string{
		".omp/profiles/work/agent", ".omp/profiles/home/agent", ".omp/profiles/Bad/agent",
		".omp/profiles/noagent",
	} {
		if err := os.MkdirAll(f.path(dir), 0o750); err != nil {
			f.t.Fatal(err)
		}
	}
}

// TestGatewayInstallPerOMPProfile installs into the named omp profiles, one
// record each, lists each in status and removes them one profile at a time.
func TestGatewayInstallPerOMPProfile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()

	f.mustRun("", "install", "gateway", "--yes", "--harness", "omp", "--omp-profile", "default",
		"--omp-profile", "work")

	for file, want := range map[string]bool{
		".omp/agent/" + ompExtension:               true,
		".omp/profiles/work/agent/" + ompExtension: true,
		".omp/profiles/home/agent/" + ompExtension: false,
	} {
		if f.exists(file) != want {
			t.Fatalf("%s exists = %v, want %v", file, !want, want)
		}
	}

	manifest := f.read(".config/hep/gateway/install.json")
	if !strings.Contains(manifest, `"gateway/qa/omp:default"`) ||
		!strings.Contains(manifest, `"gateway/qa/omp:work"`) ||
		strings.Contains(manifest, `"gateway/qa/omp"`) {
		t.Fatalf("the manifest does not key each profile:\n%s", manifest)
	}

	status := f.mustRun("", "status")
	if !strings.Contains(status, "  omp ") || !strings.Contains(status, "omp (profile work)") ||
		!strings.Contains(status, "/login hep-qa inside omp --profile work") {
		t.Fatalf("status does not list each profile:\n%s", status)
	}

	out := f.mustRun("", "status", "--json")
	if !strings.Contains(out, `"profile":"work"`) && !strings.Contains(out, `"profile": "work"`) {
		t.Fatalf("status --json does not name the profile:\n%s", out)
	}

	f.mustRun("", "uninstall", "gateway", "--yes", "--omp-profile", "work")

	if f.exists(".omp/profiles/work/agent/"+ompExtension) || !f.exists(".omp/agent/"+ompExtension) {
		t.Fatal("uninstall --omp-profile work did not remove that profile alone")
	}

	f.mustRun("", "uninstall", "gateway", "--yes")

	if f.exists(".omp/agent/" + ompExtension) {
		t.Fatal("uninstall did not remove the default profile")
	}
}

// TestGatewayInstallEveryOMPProfile: --omp-profile all is every profile omp
// has (an agent directory under a name omp accepts); uninstall removes every
// profile by default.
func TestGatewayInstallEveryOMPProfile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()

	f.mustRun(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes", "--harness", "omp",
		"--omp-profile", "all")

	for _, dir := range []string{".omp/agent", ".omp/profiles/work/agent", ".omp/profiles/home/agent"} {
		if !strings.Contains(f.read(dir+"/models.yml"), "hep-qa") {
			t.Fatalf("%s/models.yml lacks the provider", dir)
		}
	}

	if f.exists(".omp/profiles/Bad/agent/models.yml") || f.exists(".omp/profiles/noagent/agent/models.yml") {
		t.Fatal("installed into a directory omp does not use as a profile")
	}

	f.mustRun("", "uninstall", "gateway", "--yes", "--harness", "omp")

	for _, dir := range []string{".omp/agent", ".omp/profiles/work/agent", ".omp/profiles/home/agent"} {
		if f.exists(dir + "/models.yml") {
			t.Fatalf("uninstall left %s/models.yml", dir)
		}
	}
}

// TestGatewayInstallOMPActiveProfile: with --yes and no --omp-profile, hep
// installs into the profile omp runs with (OMP_PROFILE) alone.
func TestGatewayInstallOMPActiveProfile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()
	f.env = config.Source{"OMP_PROFILE": "home"}

	f.mustRun("", "install", "gateway", "--yes", "--harness", "omp")

	if !f.exists(".omp/profiles/home/agent/"+ompExtension) || f.exists(".omp/agent/"+ompExtension) ||
		f.exists(".omp/profiles/work/agent/"+ompExtension) {
		t.Fatal("--yes did not install into the active profile alone")
	}
}

// TestGatewayOMPProfileRefusals refuses an unknown or invalid profile, or
// one without omp among the harnesses, writing nothing.
func TestGatewayOMPProfileRefusals(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		code exit.Code
		args []string
	}{
		{exit.NotFound, []string{"install", "gateway", "--yes", "--harness", "omp", "--omp-profile", "nope"}},
		{exit.Usage, []string{"install", "gateway", "--yes", "--harness", "omp", "--omp-profile", "../x"}},
		{exit.Usage, []string{
			"install", "gateway", "--yes", "--harness", "omp", "--omp-profile", "all",
			"--omp-profile", "work",
		}},
		{exit.Usage, []string{"install", "gateway", "--yes", "--harness", "codex", "--omp-profile", "work"}},
		{exit.Usage, []string{"install", "hepm", "--yes", "--harness", "omp", "--omp-profile", "Work"}},
		{exit.Usage, []string{"uninstall", "gateway", "--yes", "--harness", "codex", "--omp-profile", "work"}},
		{exit.Usage, []string{"uninstall", "hepm", "--yes", "--omp-profile", "a/b"}},
	} {
		f := newFixture(t)
		f.withOMPProfiles()

		before := f.snapshot()

		if _, stderr, code := f.run("", tc.args...); code != int(tc.code) {
			t.Fatalf("%q = %d, %q; want %d", tc.args, code, stderr, tc.code)
		}

		assertSame(t, before, f.snapshot(), strings.Join(tc.args, " "))
	}
}

// TestGatewayPicksOMPProfiles: in a terminal hep asks which profiles without
// the Gateway to install into, and keeps those that have it up to date.
func TestGatewayPicksOMPProfiles(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "omp")

	f.terminal = true

	// The offer is home and work (default has it); 1 ticks home.
	_, stderr, code := f.run("1\n\ny\n", "install", "gateway", "--harness", "omp")
	if code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if !strings.Contains(stderr, "1. [ ] home") || !strings.Contains(stderr, "2. [ ] work") ||
		!strings.Contains(
			stderr,
			"Already installed, updated too: default",
		) || strings.Contains(stderr, "[ ] default") {
		t.Fatalf("the profile picker:\n%s", stderr)
	}

	if !f.exists(".omp/profiles/home/agent/"+ompExtension) || f.exists(".omp/profiles/work/agent/"+ompExtension) ||
		!f.exists(".omp/agent/"+ompExtension) {
		t.Fatal("the picked profiles were not installed alone")
	}

	// Every profile has it but work; q cancels.
	if _, stderr, code = f.run("q\n", "install", "gateway", "--harness", "omp"); code != int(exit.Usage) ||
		!strings.Contains(stderr, "1. [ ] work") || !strings.Contains(stderr, "default, home") {
		t.Fatalf("the second pick = %d:\n%s", code, stderr)
	}
}

// TestHepmInstallPerOMPProfile: an MCP product installs into each omp
// profile and removes one profile's alone.
func TestHepmInstallPerOMPProfile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()

	f.mustRun("", "install", "hepm", "--yes", "--harness", "omp", "--omp-profile", "work", "--omp-profile", "home")

	if f.exists(".omp/agent/mcp.json") || !strings.Contains(f.read(".omp/profiles/work/agent/mcp.json"), "hepm-qa") ||
		!strings.Contains(f.read(".omp/profiles/home/agent/mcp.json"), "hepm-qa") {
		t.Fatal("hepm was not installed into the named profiles alone")
	}

	if status := f.mustRun("", "status"); !strings.Contains(status, "omp (profile home)") ||
		!strings.Contains(status, "omp (profile work)") {
		t.Fatalf("status:\n%s", status)
	}

	f.mustRun("", "uninstall", "hepm", "--yes", "--omp-profile", "home")

	if f.exists(".omp/profiles/home/agent/mcp.json") || !f.exists(".omp/profiles/work/agent/mcp.json") {
		t.Fatal("uninstall --omp-profile home did not remove that profile alone")
	}

	if _, stderr, code := f.run("", "uninstall", "hepm", "--yes", "--omp-profile", "home"); code != int(exit.NotFound) {
		t.Fatalf("uninstall of a profile without hepm = %d, %q", code, stderr)
	}
}

// TestRegistryInstallPerOMPProfile: the Registry installs an agent into each
// omp profile through one agnthub run per profile (agnthub binds one), keeps
// a receipt per profile, and removes one profile's alone.
func TestRegistryInstallPerOMPProfile(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp,claude-code", "--omp-profile", "default", "--omp-profile", "work"); code != 0 {
		t.Fatalf("install registry = %d, %q", code, stderr)
	}

	git := f.registryURL + "/git/github.com/acme/agents.git#" + agentCommit
	want := []string{
		"agnthub add " + git + " --agent reviewer --harness omp --harness claude --extra omp.profile=default " +
			"--global --yes",
		"agnthub add " + git + " --agent reviewer --harness omp --extra omp.profile=work --global --yes",
	}

	if got := f.toolRuns(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tools ran %q, want %q", got, want)
	}

	if !f.exists(".omp/agent/agents/reviewer.md") || !f.exists(".omp/profiles/work/agent/agents/reviewer.md") ||
		f.exists(".omp/profiles/home/agent/agents/reviewer.md") {
		t.Fatal("the agent is not in the named omp profiles alone")
	}

	var targets []string

	for _, p := range f.registryPackages() {
		if p.Kind == "agent" && !p.Pending {
			targets = append(targets, p.Harness)
		}
	}

	if slices.Sort(targets); strings.Join(targets, " ") != "claude-code omp:default omp:work" {
		t.Fatalf("receipts for %q", targets)
	}

	if status := f.mustRun("", "status"); !strings.Contains(status, "omp (profile work) agent reviewer") {
		t.Fatalf("status:\n%s", status)
	}

	f.mustRun("", "uninstall", "registry", "--yes", "--omp-profile", "work")

	runs := f.toolRuns()
	if last := runs[len(runs)-1]; !strings.HasPrefix(last,
		"agnthub remove --harness omp --extra omp.profile=work --global --yes -- git:") ||
		!strings.HasSuffix(last, "/github.com/acme/agents.git::reviewer") {
		t.Fatalf("uninstall ran %q", runs)
	}

	if f.exists(".omp/profiles/work/agent/agents/reviewer.md") || !f.exists(".omp/agent/agents/reviewer.md") ||
		!f.exists(".claude/agents/reviewer.md") {
		t.Fatal("uninstall --omp-profile work did not remove that profile's agent alone")
	}

	f.mustRun("", "uninstall", "registry", "--yes")

	if f.exists(".omp/agent/agents/reviewer.md") || f.exists(".claude/agents/reviewer.md") {
		t.Fatal("uninstall left the agent")
	}
}

// TestSuiteInstallPerOMPProfile: the login-only Suite installs into the named
// omp profiles and removes one profile's alone.
func TestSuiteInstallPerOMPProfile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()
	f.suite = newSuiteServer(t, f.issuer).URL
	f.login()

	f.mustRun("", "install", "suite", "--yes", "--harness", "omp", "--omp-profile", "all")

	for _, dir := range []string{".omp/agent", ".omp/profiles/work/agent", ".omp/profiles/home/agent"} {
		if !strings.Contains(f.read(dir+"/mcp.json"), "suite-qa") {
			t.Fatalf("%s/mcp.json lacks the Suite", dir)
		}
	}

	f.mustRun("", "uninstall", "suite", "--yes", "--omp-profile", "default")

	if f.exists(".omp/agent/mcp.json") || !f.exists(".omp/profiles/work/agent/mcp.json") {
		t.Fatal("uninstall --omp-profile default did not remove that profile's alone")
	}
}
