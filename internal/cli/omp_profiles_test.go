package cli_test

import (
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// ompExtension is the Gateway extension's entry in an omp agent directory.
const ompExtension = "extensions/hepos-gateway-hep-qa-infra/index.ts"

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
		!strings.Contains(status, "/login hep-qa-infra inside omp --profile work") {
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
		if !strings.Contains(f.read(dir+"/models.yml"), "hep-qa-infra") {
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

// TestGatewayRefusesAliasedOMPProfiles: omp profiles whose agent directories
// are one (PI_CODING_AGENT_DIR pointing into a named profile) are refused
// while planning, before anything is written.
func TestGatewayRefusesAliasedOMPProfiles(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()
	f.env = config.Source{"PI_CODING_AGENT_DIR": f.path(".omp/profiles/work/agent")}
	before := f.snapshot()

	_, stderr, code := f.run("", "install", "gateway", "--yes", "--harness", "omp", "--omp-profile", "default",
		"--omp-profile", "work")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "use one agent directory") {
		t.Fatalf("install into aliased profiles = %d, %q", code, stderr)
	}

	assertSame(t, before, f.snapshot(), "refused aliased profiles")
}

// TestOMPProfileErrorsDoNotEcho: a rejected --omp-profile value is not
// repeated; the error keeps the valid choices.
func TestOMPProfileErrorsDoNotEcho(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()

	for _, value := range []string{"nope-xyz", "Bad\x1b]0;x"} {
		_, stderr, code := f.run("", "install", "gateway", "--yes", "--harness", "omp", "--omp-profile", value)
		if code == 0 || strings.Contains(stderr, value) {
			t.Fatalf("--omp-profile %q = %d, %q", value, code, stderr)
		}
	}

	if _, stderr, _ := f.run("", "install", "gateway", "--yes", "--harness", "omp", "--omp-profile",
		"nope-xyz"); !strings.Contains(stderr, "default, home, work") {
		t.Fatalf("the choices are missing: %q", stderr)
	}
}

// TestPiIgnoresOMPProfileDir: a PI_CODING_AGENT_DIR an omp running profile
// work passed down (with PI_PROFILE) is omp's, so Pi's files go to ~/.pi.
func TestPiIgnoresOMPProfileDir(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()
	f.env = config.Source{
		"OMP_PROFILE": "work", "PI_PROFILE": "work", "PI_CODING_AGENT_DIR": f.path(".omp/profiles/work/agent"),
	}

	f.mustRun("", "install", "gateway", "--yes", "--harness", "pi")

	if !f.exists(".pi/agent/extensions/hepos-gateway-hep-qa-infra/index.ts") ||
		f.exists(".omp/profiles/work/agent/extensions/hepos-gateway-hep-qa-infra/index.ts") {
		t.Fatal("Pi was installed into omp's profile directory")
	}
}

// TestRegistryUpgradeFailedProfileKeepsOld: when one omp profile's agnthub
// run fails before writing, its old file is not taken for the upgrade (the
// lock's revision moved with the other profile's run).
func TestRegistryUpgradeFailedProfileKeepsOld(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.withOMPProfiles()

	f.mustRun(testKey, "install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp", "--omp-profile", "default", "--omp-profile", "work")

	newer := strings.Repeat("3", 40)
	fake.reviewer.Store(&newer)

	f.env["FAKE_AGNTHUB_FAILS_PROFILE"] = "work"

	if _, _, code := f.installRegistryKey("", "--yes", "--agent", "reviewer", "--harness", "omp",
		"--omp-profile", "default"); code == 0 {
		t.Fatal("the failed upgrade succeeded")
	}

	commits := map[string]string{}

	for _, p := range f.registryPackages() {
		if p.Kind == "agent" {
			commits[p.Harness] = p.Commit
		}
	}

	if commits["omp:default"] != newer || commits["omp:work"] != agentCommit {
		t.Fatalf("receipts after a failed upgrade of work: %v", commits)
	}

	// The receipt kept at the earlier commit stays removable: its file is
	// what hep recorded, whatever the lock's shared revision says.
	delete(f.env, "FAKE_AGNTHUB_FAILS_PROFILE")

	if _, stderr, code := f.run("", "uninstall", "registry", "--yes", "--omp-profile", "work"); code != 0 ||
		f.exists(".omp/profiles/work/agent/agents/reviewer.md") || !f.exists(".omp/agent/agents/reviewer.md") {
		t.Fatalf("uninstall of the kept receipt = %d, %q", code, stderr)
	}
}

// cleanups are the agnthub --clean-dependencies runs the tools log has.
func (f *fixture) cleanups() []string {
	var cleanups []string

	for _, run := range f.toolRuns() {
		if strings.Contains(run, "--clean-dependencies") {
			cleanups = append(cleanups, run)
		}
	}

	return cleanups
}

// TestRegistryCleanupBindsEachProfile: dependencies of agents in several omp
// profiles are cleaned up per profile binding, each run naming what
// agnthub's lock has in its binding (agnthub refuses a name it no longer
// has); the skill's directory goes with its last binding.
func TestRegistryCleanupBindsEachProfile(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()

	f.mustRun(testKey, "install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent", "greeter",
		"--harness", "omp", "--omp-profile", "default", "--omp-profile", "work")
	f.mustRun("", "uninstall", "registry", "--yes")

	if cleanups := f.cleanups(); len(cleanups) != 2 || cleanups[0] != "agnthub remove --clean-dependencies "+
		"--harness omp --extra omp.profile=default --global --yes -- fixture-greeter" ||
		cleanups[1] != "agnthub remove --clean-dependencies --harness omp --extra omp.profile=work --global --yes "+
			"-- fixture-greeter" || f.exists(".agents/skills/fixture-greeter") {
		t.Fatalf("cleanups %q", cleanups)
	}
}

// plantAgnthubCopy gives agnthub's lock and ownership records another
// file of the one agent installed, file, for omp profile, as an earlier
// agnthub run there would have.
func (f *fixture) plantAgnthubCopy(file, profile string) {
	f.t.Helper()

	f.write(file, "someone else's\n")

	lockFile := ".config/agnthub/global-lock.json"
	f.write(lockFile, strings.Replace(f.read(lockFile), `"artifacts":[`,
		`"artifacts":[{"harness":"omp","path":"`+f.path(file)+`","digest":"sha256:x"},`, 1))

	records := ".local/state/agnthub/installations.json"
	f.write(records, strings.Replace(f.read(records), `"records":[`,
		`"records":[{"path":"`+f.path(file)+`","harness":"omp","settings":{"profile":"`+profile+`"}},`, 1))
}

// TestRegistryRemovesOnlyTheRecordedFile: agnthub removes every file of an
// agent in a binding, so hep refuses when the binding holds another one than
// the file it recorded, and leaves both.
func TestRegistryRemovesOnlyTheRecordedFile(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()

	f.mustRun(testKey, "install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp", "--omp-profile", "work")

	other := ".omp/profiles/work/agent/agents/reviewer-copy.md"
	f.plantAgnthubCopy(other, "work")

	if _, stderr, code := f.run("", "uninstall", "registry", "--yes"); code != int(exit.Blocked) ||
		!f.exists(other) || !f.exists(".omp/profiles/work/agent/agents/reviewer.md") {
		t.Fatalf("uninstall with another file in the binding = %d, %q", code, stderr)
	}
}

// TestRegistryRemovalCountsTheBindingEverywhere: agnthub selects an
// agent's files by its recorded binding, not by directory, so a copy of
// the same profile under another PI_CONFIG_DIR root would go too: hep
// refuses and leaves both.
func TestRegistryRemovalCountsTheBindingEverywhere(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()

	f.mustRun(testKey, "install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp", "--omp-profile", "work")

	other := ".omp-alt/profiles/work/agent/agents/reviewer.md"
	f.plantAgnthubCopy(other, "work")

	if _, stderr, code := f.run("", "uninstall", "registry", "--yes"); code != int(exit.Blocked) ||
		!f.exists(other) || !f.exists(".omp/profiles/work/agent/agents/reviewer.md") {
		t.Fatalf("uninstall with the binding's file under another root = %d, %q", code, stderr)
	}
}

// TestRegistryRemovalNeedsTheRecordedFileSelected: when agnthub's record
// of the file hep installed no longer binds it to the profile and another
// copy's does, agnthub's run would remove only that copy: hep refuses and
// leaves both.
func TestRegistryRemovalNeedsTheRecordedFileSelected(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()

	f.mustRun(testKey, "install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp", "--omp-profile", "work")

	other := ".omp-alt/profiles/work/agent/agents/reviewer.md"
	f.plantAgnthubCopy(other, "work")

	mine := ".omp/profiles/work/agent/agents/reviewer.md"
	records := ".local/state/agnthub/installations.json"
	record := `"settings":{"profile":"work"},"path":"` + f.path(mine) + `"`

	if !strings.Contains(f.read(records), record) {
		t.Fatalf("no record of %s:\n%s", mine, f.read(records))
	}

	f.write(records, strings.Replace(f.read(records), record,
		`"settings":{"profile":"home"},"path":"`+f.path(mine)+`"`, 1))

	if _, stderr, code := f.run("", "uninstall", "registry", "--yes"); code != int(exit.Blocked) ||
		!f.exists(other) || !f.exists(mine) {
		t.Fatalf("uninstall with only another copy in the binding = %d, %q", code, stderr)
	}
}

// TestRegistryCleanupNamesOnlyTheRunsHarnesses: a skill dependency is
// named only in a cleanup run with one of its harnesses (agnthub refuses
// a name it has outside the run's harness filter), also while an agent
// left still requires it.
func TestRegistryCleanupNamesOnlyTheRunsHarnesses(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()

	f.mustRun(testKey, "install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent", "greeter",
		"--harness", "claude-code")
	f.mustRun("", "install", "registry", "--auth", "key", "--yes", "--agent", "reviewer", "--harness", "omp",
		"--omp-profile", "default", "--omp-profile", "work")

	if _, stderr, code := f.run("", "uninstall", "registry", "--yes", "--harness", "omp"); code != 0 ||
		strings.Contains(stderr, "failed") || !f.exists(".claude/skills/fixture-greeter") {
		t.Fatalf("uninstall --harness omp = %d, %q", code, stderr)
	}

	if cleanups := f.cleanups(); len(cleanups) != 1 || cleanups[0] != "agnthub remove --clean-dependencies "+
		"--harness claude --harness omp --extra omp.profile=default --global --yes -- fixture-greeter" {
		t.Fatalf("cleanups %q", cleanups)
	}
}

// TestRegistryCleanupNamesOnlyTheRunsBinding: a skill dependency agnthub
// installed for one omp profile is named only in that profile's cleanup
// run (agnthub leaves it alone in another's).
func TestRegistryCleanupNamesOnlyTheRunsBinding(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()

	f.mustRun(testKey, "install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp", "--omp-profile", "default")
	f.mustRun("", "install", "registry", "--auth", "key", "--yes", "--agent", "greeter", "--harness", "omp",
		"--omp-profile", "work")

	if _, stderr, code := f.run("", "uninstall", "registry", "--yes"); code != 0 ||
		f.exists(".agents/skills/fixture-greeter") {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	if cleanups := f.cleanups(); len(cleanups) != 1 || cleanups[0] != "agnthub remove --clean-dependencies "+
		"--harness omp --extra omp.profile=work --global --yes -- fixture-greeter" {
		t.Fatalf("cleanups %q", cleanups)
	}
}

// TestRegistryCredentialFailureKeepsHepsGit: when a further omp profile's
// run gets no credential (hep's sign-in changed), the removal of what did
// not come from the Registry still runs with hep's git settings, and no
// bearer, never the process environment.
func TestRegistryCredentialFailureKeepsHepsGit(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()
	f.login()
	f.env["FAKE_AGNTHUB_FOREIGN"] = "1"

	var replaced atomic.Bool

	// The next mint after the default profile's run: another hep signs in.
	f.onRingGet = func(user string) {
		if user != "session-qa.hep.dev" || !f.exists("tools.log") ||
			!strings.Contains(f.read("tools.log"), "omp.profile=default --global --yes") ||
			!replaced.CompareAndSwap(false, true) {
			return
		}

		f.login("--replace")
	}

	_, stderr, code := f.run("", "install", "registry", "--yes", "--agent", "reviewer", "--harness", "omp",
		"--omp-profile", "default", "--omp-profile", "work")
	if code != int(exit.Blocked) || !replaced.Load() {
		t.Fatalf("install across a new sign-in = %d, %q", code, stderr)
	}

	runs := f.toolRuns()
	if runs[len(runs)-1] != "agnthub remove --global --yes -- local:/tmp/agents::helper" {
		t.Fatalf("tools ran %q", runs)
	}

	git := f.registryURL + "/git"
	url := "|url." + git + "/.insteadOf="
	want := "count=9|prompt=0|protocol=https|askpass=|skills=" + git + "/skills-sh|track=1" + url + "https://" +
		url + "http://" + url + "git://" + url + "ssh://" + url + "file://" + url + git + "/|http." + git +
		"/.followRedirects=false|credential." + git + "/.helper=|submodule.active=:(exclude,top)*"

	envs := strings.Split(strings.TrimSpace(f.read("tools.env")), "\n")
	if envs[len(envs)-1] != want {
		t.Fatalf("the removal's environment:\n%s\nwant:\n%s", envs[len(envs)-1], want)
	}
}

// TestRegistryUninstallUsesRecordedPath: uninstall finds an agent's file
// where hep recorded it, also when the environment's omp root changed since.
func TestRegistryUninstallUsesRecordedPath(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()

	f.mustRun(testKey, "install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent", "reviewer",
		"--harness", "omp", "--omp-profile", "work")

	f.env["PI_CONFIG_DIR"] = ".omp-alt"

	if _, stderr, code := f.run("", "uninstall", "registry", "--yes"); code != 0 ||
		f.exists(".omp/profiles/work/agent/agents/reviewer.md") {
		t.Fatalf("uninstall after PI_CONFIG_DIR changed = %d, %q", code, stderr)
	}
}

// TestRegistrySkillPerOMPProfile: a skill for omp goes into the shared
// directory, which the install says every profile and other harnesses read; each
// profile has its receipt, and the copy stays until the last harness lets go.
func TestRegistrySkillPerOMPProfile(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()

	install := func(args ...string) string {
		t.Helper()

		_, stderr, code := f.installRegistryKey(testKey, append([]string{
			"--key-stdin", "--yes", "--skill", "pdf", "--harness", "omp",
		}, args...)...)
		if code != 0 {
			t.Fatalf("install %v = %d, %q", args, code, stderr)
		}

		return stderr
	}

	receipts := func(want string) {
		t.Helper()

		var targets []string

		for _, p := range f.registryPackages() {
			if p.Pending {
				t.Errorf("not verified: %+v", p)
			}

			if p.Harness != "" {
				targets = append(targets, p.Harness)
			}
		}

		if slices.Sort(targets); strings.Join(targets, " ") != want {
			t.Errorf("receipts for %q, want %q", targets, want)
		}
	}

	for _, args := range [][]string{{"--dry-run", "--omp-profile", "work"}, {"--omp-profile", "work"}} {
		if stderr := install(args...); !strings.Contains(stderr, "every omp profile sees it") ||
			!strings.Contains(stderr, "Codex") {
			t.Errorf("install %v does not say who sees the skill: %q", args, stderr)
		}
	}

	receipts("omp:work")

	if want := " --skill pdf --agent universal --global --yes"; !strings.HasSuffix(f.toolRuns()[0], want) {
		t.Errorf("ran %q, want %q", f.toolRuns(), want)
	}

	if !strings.Contains(f.read(".config/hep/gateway/install.json"), `"version": 5`) {
		t.Error("an older hep, which cannot update the skill, would take the manifest")
	}

	install("--omp-profile", "home")

	if _, stderr, code := f.installRegistryKey("", "--yes", "--skill", "pdf", "--harness", "pi"); code != 0 {
		t.Fatalf("install for Pi = %d, %q", code, stderr)
	}

	receipts("omp:home omp:work pi")

	if status := f.mustRun("", "status"); !strings.Contains(status, "omp (profile work) skill pdf") {
		t.Errorf("status:\n%s", status)
	}

	for _, step := range []struct{ harness, profile, left, users string }{
		{"omp", "work", "omp:home pi", "omp (profile home), Pi"},
		{"pi", "", "omp:home", "omp (profile home)"},
	} {
		args := []string{"uninstall", "registry", "--yes", "--harness", step.harness}
		if step.profile != "" {
			args = append(args, "--omp-profile", step.profile)
		}

		if out := f.mustRun("", args...); !strings.Contains(out, "stays in ~/.agents/skills for "+step.users) {
			t.Errorf("%v does not say the skill is still visible: %s", args, out)
		}

		receipts(step.left)

		if !f.exists(sharedSkill) {
			t.Fatalf("%v removed the copy others use", args)
		}
	}

	f.mustRun("", "uninstall", "registry", "--yes", "--harness", "omp")

	if f.exists(sharedSkill) || strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
		t.Error("the last uninstall left the skill")
	}
}

// TestRegistrySkillForOMPKeepsOthers: hep neither replaces a shared skill it did
// not install nor removes one that changed since.
func TestRegistrySkillForOMPKeepsOthers(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.write(sharedSkill+"/SKILL.md", "mine")

	args := []string{"--key-stdin", "--yes", "--skill", "pdf", "--harness", "omp"}
	if _, stderr, code := f.installRegistryKey(testKey, args...); code != int(exit.Conflict) ||
		f.read(sharedSkill+"/SKILL.md") != "mine" {
		t.Fatalf("install over a person's skill = %d, %q", code, stderr)
	}

	if err := os.RemoveAll(f.path(sharedSkill)); err != nil {
		t.Fatal(err)
	}

	if _, stderr, code := f.installRegistryKey(testKey, args...); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	f.write(sharedSkill+"/SKILL.md", "edited")

	if _, stderr, code := f.run("", "uninstall", "registry", "--yes"); code != int(exit.Blocked) ||
		f.read(sharedSkill+"/SKILL.md") != "edited" {
		t.Fatalf("uninstall of an edited skill = %d, %q", code, stderr)
	}
}
