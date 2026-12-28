package cli_test

import (
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// dependencyRow lists greeter's skill with a flag.
func dependencyRow(fake *fakeRegistry) {
	rows := skillRow("fixture-greeter", "acme/skills", skillCommit, `"state":"approved","identity":{"author":{`+
		`"name":"Acme","domain":"acme.example","status":"verified"},"flag":"red","checks":[{"code":"new_repository",`+
		`"flag":"red","age_days":9}]}`)
	fake.moreSkills.Store(&rows)
}

// TestSubagentNamesWhatItBrings: the question, a dry run and the report name each
// skill an agent brings along, with who published it and what the Registry
// noticed.
func TestSubagentNamesWhatItBrings(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.login()
	dependencyRow(fake)

	s := f.openTTY()
	done := s.start(f, "skills", "add", "--subagent", "greeter", "--harness", "claude-code")
	s.expect("agent greeter")
	s.expect("requires skill fixture-greeter from github.com/acme/skills")
	s.expect("Verified author: Acme (acme.example)")
	s.expect("RED FLAG: the repository was created 9 days ago.")
	s.expect("Continue?")
	s.keys("n")

	if code := s.exit(done); code != 0 || len(f.toolRuns()) != 0 || f.exists(".claude/agents/greeter.md") {
		t.Fatalf("a no = %d, ran %q", code, f.toolRuns())
	}

	f.noTerminal()
	f.tty = nil

	for _, flag := range []string{"--dry-run", "--yes"} {
		out, stderr, code := f.run(
			"",
			"skills",
			"add",
			"--subagent",
			"greeter",
			"--harness",
			"claude-code",
			"--json",
			flag,
		)
		if code != 0 || !strings.Contains(stderr, "requires skill fixture-greeter from github.com/acme/skills") ||
			!strings.Contains(stderr, "RED FLAG: the repository was created 9 days ago.") ||
			!strings.Contains(out, `"requires":`) {
			t.Errorf("%s = %d, %s, %q", flag, code, out, stderr)
		}
	}
}

// TestSubagentRefusesHeposSkills: an agent does not bring hepos's own skills,
// which the plugin has.
func TestSubagentRefusesHeposSkills(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.login()
	f.env["FAKE_AGNTHUB_DEP_REPO"] = "hepdevorg/hep-plugins"

	if _, stderr, code := f.run("", "skills", "add", "--subagent", "greeter", "--harness", "copilot", "--yes"); code !=
		int(exit.Conflict) || !strings.Contains(stderr, "one of hepos's own skills") || len(f.toolRuns()) != 0 {
		t.Errorf("add = %d, %q", code, stderr)
	}
}

// TestProjectRefusesHeposSkills: the project form installs none of hepos's own
// skills either, and asks the Registry nothing.
func TestProjectRefusesHeposSkills(t *testing.T) {
	t.Parallel()

	for _, repo := range []string{"hepdevorg/skills", "HepDevOrg/hep-plugins"} {
		f, fake := newRegistryFixture(t)
		f.login()

		if _, stderr, code := f.run("", "skills", "add", repo, "--skill", "hepos-brain", "--agent", "claude-code",
			"--yes"); code != int(exit.Blocked) || !strings.Contains(stderr, "come with the hepos plugin") ||
			fake.requests.Load() != 0 {
			t.Errorf("%s = %d, %q", repo, code, stderr)
		}
	}
}

// TestSkillForPersonAndProject: a skill this project has already is not installed
// for the person too unless they say so in a terminal; an update still works.
func TestSkillForPersonAndProject(t *testing.T) {
	t.Parallel()

	const says = "this project already has the skill pdf (~/project/.agents/skills/pdf)"

	f, _ := moreSkillsFixture(t)
	f.write("project/.git/HEAD", "")
	f.write("project/.agents/skills/pdf/SKILL.md", "the project's")

	add := []string{"skills", "add", "pdf", "--harness", "codex"}

	if _, stderr, code := f.run("", append(add, "--yes")...); code != int(exit.Blocked) ||
		!strings.Contains(stderr, says) || f.exists(sharedSkill) || len(f.toolRuns()) != 0 {
		t.Errorf("--yes = %d, %q", code, stderr)
	}

	if _, stderr, code := f.run("", append(add, "--dry-run")...); code != 0 || !strings.Contains(stderr, says) {
		t.Errorf("--dry-run = %d, %q", code, stderr)
	}

	s := f.openTTY()
	done := s.start(f, add...)
	s.expect(says)
	s.expect("Continue?")
	s.keys("y")

	if code := s.exit(done); code != 0 || !f.exists(sharedSkill) {
		t.Fatalf("a yes = %d\n%s", code, s.seen)
	}

	f.noTerminal()
	f.tty = nil
	f.mustRun("", "skills", "update", "--yes")

	// What an agent brings along counts too.
	f.write("project/.claude/skills/fixture-greeter/SKILL.md", "the project's")

	if _, stderr, code := f.run("", "skills", "add", "--subagent", "greeter", "--harness", "copilot", "--yes"); code !=
		int(exit.Blocked) || !strings.Contains(stderr, "already has the skill fixture-greeter") {
		t.Errorf("an agent's skill = %d, %q", code, stderr)
	}
}

// TestProjectSkillInstalledForPerson: the reverse: a skill the person has goes
// into the project only after they say so in a terminal.
func TestProjectSkillInstalledForPerson(t *testing.T) {
	t.Parallel()

	const says = "the skill binary-skill is already installed for you (~/.agents/skills/binary-skill)"

	f := nativeBundleFixture(t, nativeSkillBundle())
	f.write(".agents/skills/binary-skill/SKILL.md", "the person's")

	add := []string{"skills", "add", "acme/approved", "--skill", "binary-skill", "--agent", "claude-code"}

	if _, stderr, code := f.run("", append(add, "--yes")...); code != int(exit.Blocked) ||
		!strings.Contains(stderr, says) || f.exists("project/.agents") || f.exists("project/.claude") {
		t.Errorf("--yes = %d, %q", code, stderr)
	}

	f.stdin, f.terminal = strings.NewReader("y\n"), true

	if _, stderr, code := f.run("", add...); code != 0 || !strings.Contains(stderr, says) ||
		!f.exists("project/.agents/skills/binary-skill/SKILL.md") {
		t.Errorf("a yes = %d, %q", code, stderr)
	}

	f.noTerminal()

	// It is there: nothing is about to be added.
	if out, stderr, code := f.run("", append(add, "--yes")...); code != 0 || !strings.HasPrefix(out, "Already") {
		t.Errorf("again = %d, %q, %q", code, out, stderr)
	}
}

// TestSkillsUninstalledMeanwhile: unticking a skill another hep just uninstalled
// with everything else says so instead of crashing.
func TestSkillsUninstalledMeanwhile(t *testing.T) {
	t.Parallel()

	f, _ := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "pdf", "--harness", "claude-code", "--yes")

	s := f.openTTY()
	done := s.start(f, "skills")
	s.expect("Skills and subagents your workspace approved")
	f.editManifest(func(manifest *gateway.Manifest) { delete(manifest.Installs, "registry/qa/agnthub") })
	// Down past lint and notes to pdf, which is installed.
	s.keys(keyDown + keyDown + " " + keyEnter)

	s.expect("installed any more")

	if code := s.exit(done); code != int(exit.NotFound) {
		t.Errorf("hep skills = %d\n%s", code, s.seen)
	}
}
