package cli_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

const (
	lintCommit  = "1c2d5d960d87126ff3b3a8af1a104b7db67560ba"
	newerCommit = "5555555555555555555555555555555555555555"
)

// skillRow is a row of the fake Registry's skill listing after pdf's.
func skillRow(name, repo, commit, latest string) string {
	return `,{"id":"","name":"` + name + `","source":{"url":"https://github.com/` + repo + `"},"latest":{"commit":"` +
		commit + `","description":"The ` + name + `",` + latest + `}}`
}

// moreSkillsFixture is a signed-in fixture whose workspace also approved lint,
// notes and one of hepos's own skills, refused deploy and holds review back for
// a review.
func moreSkillsFixture(t *testing.T) (*fixture, *fakeRegistry) {
	t.Helper()

	f, fake := newRegistryFixture(t)
	f.login()

	rows := skillRow("lint", "acme/tools", lintCommit, `"state":"approved","identity":{"author":{"name":"Acme",`+
		`"domain":"acme.example","status":"verified"},"flag":"red","checks":[{"code":"new_repository","flag":"red",`+
		`"age_days":9}]}`) +
		skillRow("notes", "acme/skills", lintCommit, `"state":"approved"`) +
		skillRow("hepos-brain", "hepdevorg/skills", lintCommit, `"state":"approved"`) +
		skillRow(
			"deploy",
			"acme/skills",
			lintCommit,
			`"state":"rejected","floor":{"passed":true},"reasons":[{"code":"rejected"}]`,
		) +
		skillRow("review", "acme/skills", lintCommit, `"state":"pending","floor":{"passed":true},"reasons":[`+
			`{"code":"review_required"}]`)
	fake.moreSkills.Store(&rows)

	return f, fake
}

type shelfReport struct {
	Entries []struct {
		Kind      string   `json:"kind"`
		Name      string   `json:"name"`
		Source    string   `json:"source"`
		Approved  string   `json:"approved_version"`
		Installed string   `json:"installed_version"`
		State     string   `json:"state"`
		Error     string   `json:"error"`
		Tools     []string `json:"tools"`
		Harnesses []string `json:"harnesses"`
		Changed   bool     `json:"changed"`
	} `json:"entries"`
	Removal *struct {
		Removed []struct {
			Name      string   `json:"name"`
			Harnesses []string `json:"harnesses"`
		} `json:"removed"`
	} `json:"removal"`
	Kind string `json:"kind"`
}

func (f *fixture) shelf(args ...string) shelfReport {
	f.t.Helper()

	var report shelfReport

	out := f.mustRun("", append(args, "--json")...)
	if err := sonic.Unmarshal([]byte(out), &report); err != nil {
		f.t.Fatalf("%q: %v: %s", args, err, out)
	}

	return report
}

// toolsWith are the tools with receipts of the artifact name.
func (f *fixture) toolsWith(name string) string {
	f.t.Helper()

	var tools []string

	for _, p := range f.registryPackages() {
		if p.Name == name && p.Harness != "" {
			tools = append(tools, p.Harness)
		}
	}

	slices.Sort(tools)

	return strings.Join(tools, " ")
}

// TestSkillsPicker: `hep skills` in a terminal is one list. Ticking adds a
// skill to the tools picked next, unticking removes one, and one that stays
// ticked is brought to the newer approved version, all after one question that
// shows who published what is new.
func TestSkillsPicker(t *testing.T) {
	t.Parallel()

	f, fake := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "--yes", "pdf", "--harness", "codex")
	f.mustRun("", "skills", "add", "--yes", "notes", "--harness", "pi")

	newer := newerCommit
	fake.skill.Store(&newer)

	f.env["LANG"] = "C.UTF-8"
	s := f.openTTY()
	done := s.start(f, "skills")
	s.expect("Skills and subagents your workspace approved (hepos QA):")
	s.expect("+ lint")
	s.expect("skill     new")
	s.expect("✓ notes")
	s.expect("skill     up to date in Pi")
	s.expect("↑ pdf")
	s.expect("skill     update in Codex")
	s.expect("+ greeter")
	s.expect("subagent  new")
	s.expect("they come with the hepos plugin")
	s.keys(" " + keyDown + " " + keyEnter)
	s.expect("Add lint to:")
	s.expect("◉ Codex")
	s.expect("◉ Pi")
	s.keys(keyEnter)
	s.expect("- skill notes out of Pi")
	s.expect("↑ skill pdf (5555555) for Codex")
	s.expect("+ skill lint (1c2d5d9) for Codex, Pi")
	s.expect("✓ Verified author: Acme (acme.example), from github.com/acme/tools")
	s.expect("RED FLAG: the repository was created 9 days ago.")
	s.expect("Continue?")
	s.keys("y")

	if code := s.exit(done); code != 0 {
		t.Fatalf("hep skills = %d\n%s", code, s.seen)
	}

	if strings.Contains(s.seen, "hepos-brain") || strings.Contains(s.seen, "deploy") {
		t.Errorf("the list shows what it cannot install:\n%s", s.seen)
	}

	f.noTerminal()
	f.tty = nil

	if got := f.toolsWith("lint") + "|" + f.toolsWith("notes") + "|" + f.toolsWith("pdf"); got != "codex pi||codex" {
		t.Errorf("installed in %q", got)
	}

	if f.exists(".agents/skills/notes") || !f.exists(".agents/skills/lint/SKILL.md") {
		t.Error("the files do not match the picks")
	}

	f.skillAt(sharedSkill, newerCommit)
}

// TestSkillsPickerConflicts: the list takes both kinds in one run, so what goes
// out must not hide a conflict of the other kind: it is refused before anything
// is removed.
func TestSkillsPickerConflicts(t *testing.T) {
	t.Parallel()

	const agentFile = ".claude/agents/reviewer.md"

	// One name in both kinds: the subagent goes out, the skill's place is taken.
	f, fake := moreSkillsFixture(t)
	rows := skillRow("reviewer", "acme/skills", lintCommit, `"state":"approved"`)
	fake.moreSkills.Store(&rows)
	f.mustRun("", "skills", "add", "--yes", "--subagent", "reviewer", "--harness", "claude-code")
	f.write(".agents/skills/reviewer/SKILL.md", "mine")

	// pdf and reviewer, the skills, then greeter, two planners and reviewer.
	s := f.openTTY()
	done := s.start(f, "skills")
	s.expect("Skills and subagents your workspace approved")
	s.keys(keyDown + " " + strings.Repeat(keyDown, 4) + " " + keyEnter)
	s.expect("Add reviewer to:")
	s.keys(keyEnter)
	s.expect("nothing was changed")

	if code := s.exit(
		done,
	); code != int(exit.Conflict) || !f.exists(agentFile) ||
		f.read(".agents/skills/reviewer/SKILL.md") != "mine" {
		t.Errorf("one name in both kinds = %d\n%s", code, s.seen)
	}

	// A skill goes out, and the subagent's file is somebody else's.
	f, _ = newRegistryFixture(t)
	f.login()
	f.mustRun("", "skills", "add", "--yes", "pdf", "--harness", "claude-code")
	f.write(agentFile, "mine")

	s = f.openTTY()
	done = s.start(f, "skills")
	s.expect("Skills and subagents your workspace approved")
	s.keys(" " + strings.Repeat(keyDown, 4) + " " + keyEnter)
	s.expect("Add reviewer to:")
	s.keys(keyEnter)
	s.expect("nothing was changed")

	if code := s.exit(
		done,
	); code != int(exit.Conflict) || !f.exists(".claude/skills/pdf/SKILL.md") ||
		f.read(agentFile) != "mine" {
		t.Errorf("a skill out, a subagent in conflict = %d\n%s", code, s.seen)
	}
}

// TestSkillsPickerReplacesSubagent: only the file of the very subagent that goes
// out is free for one that comes in, as when one repository's planner takes the
// place of another's. A file nobody removes is still a conflict.
func TestSkillsPickerReplacesSubagent(t *testing.T) {
	t.Parallel()

	const planner, reviewer = ".claude/agents/planner.md", ".claude/agents/reviewer.md"

	f, _ := newRegistryFixture(t)
	f.login()
	f.mustRun("", "skills", "add", "--yes", "--subagent", "acme/agents:planner", "--harness", "claude-code")
	f.write(reviewer, "mine")

	// pdf, greeter, acme's planner, the other planner and reviewer.
	pick := func(more string) (*screen, <-chan int) {
		s := f.openTTY()
		done := s.start(f, "skills")
		s.expect("Skills and subagents your workspace approved")
		s.keys(keyDown + keyDown + " " + keyDown + more + keyEnter)
		s.expect("Add ")
		s.keys(keyEnter)

		return s, done
	}

	s, done := pick(keyDown + " ")
	s.expect("nothing was changed")

	if code := s.exit(done); code != int(exit.Conflict) || !f.exists(planner) || f.read(reviewer) != "mine" {
		t.Errorf("one out, another in conflict = %d\n%s", code, s.seen)
	}

	s, done = pick(" ")
	s.expect("Continue?")
	s.keys("y")

	if code := s.exit(done); code != 0 {
		t.Fatalf("one planner for another = %d\n%s", code, s.seen)
	}

	f.noTerminal()
	f.tty = nil

	if packages := f.registryPackages(); len(packages) != 1 || !f.exists(planner) ||
		!strings.Contains(packages[0].Source, "/other/agents") {
		t.Errorf("installed %+v", packages)
	}
}

// TestSkillsPickerRequiredSkill: a skill and a subagent that requires one of that
// name, picked together. From one repository they share it, as when each is added
// on its own; from two they are refused before anything changes.
func TestSkillsPickerRequiredSkill(t *testing.T) {
	t.Parallel()

	const (
		shared, inClaude = ".agents/skills/fixture-greeter", ".claude/skills/fixture-greeter"
		reviewer         = ".claude/agents/reviewer.md"
	)

	// With out, the subagent reviewer is installed and goes out in the same run.
	pick := func(repo string, out bool) (*fixture, *screen, <-chan int) {
		f, fake := moreSkillsFixture(t)
		rows := skillRow("fixture-greeter", repo, skillCommit, `"state":"approved"`)
		fake.moreSkills.Store(&rows)
		f.mustRun("", "skills", "add", "--yes", "pdf", "--harness", "claude-code,copilot")

		untick := ""

		if out {
			f.mustRun("", "skills", "add", "--yes", "--subagent", "reviewer", "--harness", "claude-code")

			untick = strings.Repeat(keyDown, 3) + " "
		}

		// fixture-greeter and pdf, the skills, then greeter, two planners and
		// reviewer.
		s := f.openTTY()
		done := s.start(f, "skills")
		s.expect("Skills and subagents your workspace approved")
		s.keys(" " + keyDown + keyDown + " " + untick + keyEnter)
		s.expect("Add fixture-greeter to:")
		s.keys(keyEnter)
		s.expect("Add greeter to:")
		s.keys(keyEnter)

		return f, s, done
	}

	f, s, done := pick("acme/skills", false)
	s.expect("Continue?")
	s.keys("y")

	if code := s.exit(done); code != 0 {
		t.Fatalf("one repository = %d\n%s", code, s.seen)
	}

	f.noTerminal()
	f.tty = nil

	if !registry.LinksTo(f.path(inClaude), f.path(shared)) ||
		f.read(shared+"/SKILL.md") != "fixture-greeter at "+skillCommit+"\n" ||
		f.toolsWith("fixture-greeter") != "claude-code copilot" || f.toolsWith("greeter") != "claude-code copilot" {
		t.Errorf("installed %+v", f.registryPackages())
	}

	f.mustRun("", "skills", "remove", "--yes", "--subagent", "greeter")

	if f.read(shared+"/SKILL.md") != "fixture-greeter at "+skillCommit+"\n" {
		t.Error("the skill went with the subagent")
	}

	f.mustRun("", "skills", "remove", "--yes", "fixture-greeter", "pdf")

	if f.exists(shared) || registry.Exists(f.path(inClaude)) || len(f.registryPackages()) != 0 {
		t.Errorf("left %+v", f.registryPackages())
	}

	for _, out := range []bool{false, true} {
		f, s, done = pick("other/skills", out)
		s.expect("this run installs the one from github.com/other/skills")

		if code := s.exit(done); code != int(exit.Conflict) || f.exists(shared) ||
			f.exists(".claude/agents/greeter.md") || f.exists(reviewer) != out {
			t.Errorf("two repositories, a subagent out: %t = %d\n%s", out, code, s.seen)
		}
	}
}

// TestSkillsPickerSkillsFirst: skills are installed before a subagent is updated:
// the new version may bring one of them along, which the skills CLI would then
// write over.
func TestSkillsPickerSkillsFirst(t *testing.T) {
	t.Parallel()

	f, fake := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "--yes", "--subagent", "reviewer", "--harness", "copilot")

	newer := newerCommit
	fake.reviewer.Store(&newer)

	before := len(f.toolRuns())
	s := f.openTTY()
	done := s.start(f, "skills")
	s.expect("Skills and subagents your workspace approved")
	s.keys(" " + keyEnter)
	s.expect("Add lint to:")
	s.keys(keyEnter)
	s.expect("Continue?")
	s.keys("y")

	if code := s.exit(done); code != 0 {
		t.Fatalf("hep skills = %d\n%s", code, s.seen)
	}

	if runs := f.toolRuns()[before:]; len(runs) != 2 || !strings.HasPrefix(runs[0], "skills add ") ||
		!strings.HasPrefix(runs[1], "agnthub add ") {
		t.Errorf("ran %q", runs)
	}
}

// TestSkillsPickerCancelled: a no, or q in the list, changes nothing.
func TestSkillsPickerCancelled(t *testing.T) {
	t.Parallel()

	for keys, want := range map[string]exit.Code{"n": exit.OK, "q": exit.Usage} {
		f, _ := moreSkillsFixture(t)
		s := f.openTTY()
		done := s.start(f, "skills")
		s.expect("Skills and subagents your workspace approved")

		if keys == "n" {
			s.keys(" " + keyEnter)
			s.expect("Add lint to:")
			// No tool has hepos: nothing is ticked.
			s.keys(" " + keyEnter)
			s.expect("Continue?")
		}

		s.keys(keys)

		if code := s.exit(done); code != int(want) || f.exists("tools.log") ||
			f.exists(".config/hep/gateway/install.json") {
			t.Errorf("%q = %d\n%s", keys, code, s.seen)
		}
	}
}

// TestSubagentPicker: `hep skills add --subagent` without --harness asks which
// tools, each omp profile apart, the ones with hepos ticked. In the list of
// `hep skills`, a skill to add and a subagent to take out go through one
// question.
func TestSubagentPicker(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.withOMPProfiles()
	f.login()
	f.env["LANG"] = "C.UTF-8"
	f.mustRun("", "skills", "add", "--yes", "--subagent", "greeter", "--harness", "omp", "--omp-profile", "work")

	s := f.openTTY()
	done := s.start(f, "skills", "add", "--subagent", "reviewer")
	s.expect("Add reviewer to:")
	s.expect("○ omp")
	s.expect("◉ omp · work")
	s.expect("○ Claude Code")
	s.keys(keyEnter)
	s.expect("+ subagent reviewer (ed74d11) for omp (profile work)")
	s.expect("Continue?")
	s.keys("y")

	if code := s.exit(done); code != 0 {
		t.Fatalf("skills add --subagent = %d\n%s", code, s.seen)
	}

	if f.exists(".omp/agent/agents/reviewer.md") || !f.exists(".omp/profiles/work/agent/agents/reviewer.md") {
		t.Error("the agent is not in the ticked profile alone")
	}

	// Tick pdf, the only skill, which is first, and untick greeter after it.
	done = s.start(f, "skills")
	s.expect("Skills and subagents your workspace approved (hepos QA):")
	s.expect("✓ greeter")
	s.keys(" " + keyDown + " " + keyEnter)
	s.expect("Add pdf to:")
	s.expect("◉ omp · work")
	s.keys(keyEnter)
	s.expect("- subagent greeter out of omp (profile work)")
	s.expect("+ skill pdf")
	s.expect("Continue?")
	s.keys("y")

	if code := s.exit(done); code != 0 || f.exists(".omp/profiles/work/agent/agents/greeter.md") ||
		!f.exists(sharedSkill) || !f.exists(".omp/profiles/work/agent/agents/reviewer.md") {
		t.Fatalf("skills = %d\n%s", code, s.seen)
	}
}

// TestSkillsList: without a terminal `hep skills` prints what `hep skills list`
// does: approved and installed skills and subagents, saying which is which, with
// the tools that have them, and not hepos's own.
func TestSkillsList(t *testing.T) {
	t.Parallel()

	f, fake := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "--yes", "pdf", "notes", "--harness", "codex,claude-code")

	newer := newerCommit
	fake.skill.Store(&newer)

	// The workspace no longer approves notes.
	rows := skillRow("lint", "acme/tools", lintCommit, `"state":"approved"`) +
		skillRow("hepos-brain", "hepdevorg/skills", lintCommit, `"state":"approved"`)
	fake.moreSkills.Store(&rows)

	out := f.mustRun("", "skills", "list")
	if bare := f.mustRun("", "skills"); bare != out {
		t.Errorf("hep skills printed %q, hep skills list %q", bare, out)
	}

	for _, want := range []string{
		"+ lint      skill     github.com/acme/tools    1c2d5d9  new\n",
		"! notes     skill     github.com/acme/skills   1c2d5d9  no longer approved in Claude Code, Codex\n",
		"^ pdf       skill     github.com/acme/skills   e4bb5d9 -> 5555555  update in Claude Code, Codex\n",
		"+ reviewer  subagent  github.com/acme/agents   ed74d11  new\n",
		"hepos's own skills are not listed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the list lacks %q:\n%s", want, out)
		}
	}

	report := f.shelf("skills", "list")
	if len(report.Entries) != 7 {
		t.Fatalf("listed %+v", report)
	}

	for i, entry := range report.Entries {
		want := "skill"
		if i > 2 {
			want = "agent"
		}

		if entry.Kind != want {
			t.Errorf("listed %+v as %q, want %q", entry, entry.Kind, want)
		}
	}

	pdf := report.Entries[2]
	if pdf.Name != "pdf" || pdf.Source != "github.com/acme/skills" || pdf.Approved != newerCommit ||
		pdf.Installed != skillCommit || pdf.State != "update" || strings.Join(pdf.Tools, " ") != "claude-code codex" {
		t.Errorf("listed %+v", pdf)
	}
}

// TestSkillsNameOneKind: skills are arguments and subagents are --subagent; a
// command takes one kind, and `update` without names stays with the skills.
func TestSkillsNameOneKind(t *testing.T) {
	t.Parallel()

	f, fake := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "--yes", "--subagent", "reviewer", "--harness", "claude-code")

	runs := len(f.toolRuns())

	for _, args := range [][]string{
		{"add", "pdf", "--subagent", "reviewer"},
		{"add", "--subagent="},
		{"add", "acme/agents", "--subagent", "reviewer"},
		{"update", "pdf", "--subagent", "all"},
		{"update", "--subagent="},
		{"remove", "pdf", "--subagent", "reviewer"},
		{"remove"},
		// The project preview takes one of either.
		{"add", "acme/skills", "--skill", "pdf", "--subagent", "reviewer", "--agent", "claude-code"},
		{"add", "acme/agents", "--subagent", "reviewer", "--agent", "codex"},
		{"add", "acme/agents", "--subagent", "reviewer", "--agent", "claude-code", "--harness", "claude-code"},
	} {
		if _, stderr, code := f.run("", slices.Concat([]string{"skills"}, args, []string{"--yes"})...); code !=
			int(exit.Usage) || strings.Contains(stderr, "unknown flag") {
			t.Errorf("skills %q = %d, %q", args, code, stderr)
		}
	}

	newer := newerCommit
	fake.reviewer.Store(&newer)

	if out := f.mustRun("", "skills", "update", "--yes"); !strings.Contains(out, "installed no skills") ||
		len(f.toolRuns()) != runs {
		t.Errorf("update of the skills touched the subagent: %q", out)
	}

	if _, stderr, code := f.run("", "skills", "remove", "--yes", "reviewer"); code != int(exit.NotFound) ||
		!strings.Contains(stderr, "is no skill hep installed") {
		t.Errorf("remove of a subagent as a skill = %d, %q", code, stderr)
	}

	report := f.shelf("skills", "update", "--subagent", "all", "--yes")
	if len(report.Entries) != 1 || report.Kind != "agent" || report.Entries[0].Name != "reviewer" ||
		!report.Entries[0].Changed {
		t.Errorf("update --subagent all reported %+v", report)
	}
}

// TestSkillsAddWithoutHarness: without a terminal a skill goes to the tools that
// have hepos; with none the command says what to do.
func TestSkillsAddWithoutHarness(t *testing.T) {
	t.Parallel()

	f, _ := moreSkillsFixture(t)

	if _, stderr, code := f.run("", "skills", "add", "--yes", "pdf"); code != int(exit.NotFound) ||
		!strings.Contains(stderr, "no tool has hepos yet") || f.exists("tools.log") {
		t.Fatalf("add with no tool set up = %d, %q", code, stderr)
	}

	f.mustRun("", "install", "--harness", "codex,opencode", "--no-plugin", "--yes")
	f.mustRun("", "skills", "add", "--yes", "pdf")

	if got := f.toolsWith("pdf"); got != "codex opencode" {
		t.Errorf("installed in %q", got)
	}
}

// TestSkillsUpdate: update brings what is installed to the newest approved
// version, in every tool that has it, and nothing else; a second one changes
// nothing.
func TestSkillsUpdate(t *testing.T) {
	t.Parallel()

	f, fake := moreSkillsFixture(t)

	if out := f.mustRun("", "skills", "update", "--yes"); !strings.Contains(out, "installed no skills") {
		t.Errorf("update of nothing: %q", out)
	}

	f.mustRun("", "skills", "add", "--yes", "pdf", "notes", "--harness", "codex,claude-code")

	newer := newerCommit
	fake.skill.Store(&newer)

	if out := f.mustRun(
		"",
		"skills",
		"update",
		"--yes",
		"notes",
	); !strings.Contains(out, "✓") &&
		!strings.Contains(out, "=") ||
		strings.Contains(out, "pdf") {
		t.Errorf("update notes: %q", out)
	}

	f.skillAt(sharedSkill, skillCommit)

	report := f.shelf("skills", "update", "--yes")
	if len(report.Entries) != 2 || report.Entries[0].Name != "pdf" || !report.Entries[0].Changed ||
		report.Entries[0].State != "update" || report.Entries[1].Changed {
		t.Errorf("update reported %+v", report)
	}

	f.skillAt(sharedSkill, newerCommit)

	runs := len(f.toolRuns())

	for _, entry := range f.shelf("skills", "update", "--yes").Entries {
		if entry.Changed || entry.State != "up_to_date" {
			t.Errorf("a second update reported %+v", entry)
		}
	}

	if len(f.toolRuns()) != runs {
		t.Error("a second update ran a tool")
	}

	if _, stderr, code := f.run("", "skills", "update", "--yes", "lint"); code != int(exit.NotFound) ||
		!strings.Contains(stderr, "is no skill hep installed") {
		t.Errorf("update of one not installed = %d, %q", code, stderr)
	}

	// No longer approved: it stays, and hep says so.
	none := ""
	fake.moreSkills.Store(&none)

	if _, stderr, code := f.run("", "skills", "update", "--yes"); code != 0 ||
		!strings.Contains(stderr, "no longer approves the skill notes") || f.toolsWith("notes") == "" {
		t.Errorf("update with one no longer approved = %d, %q", code, stderr)
	}

	if _, stderr, code := f.run("", "skills", "update", "--yes", "notes"); code != int(exit.NotFound) ||
		!strings.Contains(stderr, "no longer approves") {
		t.Errorf("update of one no longer approved = %d, %q", code, stderr)
	}
}

// TestSubagentUpdate: an agent's update goes to every tool that has it.
func TestSubagentUpdate(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.login()
	f.mustRun("", "skills", "add", "--yes", "--subagent", "reviewer", "--harness", "copilot,claude-code")

	newer := newerCommit
	fake.reviewer.Store(&newer)
	f.mustRun("", "skills", "update", "--yes", "--subagent", "reviewer")

	for _, file := range []string{".claude/agents/reviewer.md", ".copilot/agents/reviewer.agent.md"} {
		if got := f.read(file); got != "agent reviewer at "+newerCommit+"\n" {
			t.Errorf("%s after the update: %q", file, got)
		}
	}
}

// TestSkillsRemove: a skill leaves one tool of several and stays for the others;
// another skill is not touched. Removing needs no sign-in.
func TestSkillsRemove(t *testing.T) {
	t.Parallel()

	f, _ := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "--yes", "pdf", "notes", "--harness", "codex,claude-code,pi")
	f.mustRun("", "logout")

	report := f.shelf("skills", "remove", "--yes", "pdf", "--harness", "claude-code")
	if report.Removal == nil || len(report.Removal.Removed) != 1 ||
		strings.Join(report.Removal.Removed[0].Harnesses, " ") != "claude-code" {
		t.Errorf("remove reported %+v", report)
	}

	if registry.Exists(f.path(claudeSkill)) || !f.exists(sharedSkill) || f.toolsWith("pdf") != "codex pi" ||
		f.toolsWith("notes") != "claude-code codex pi" {
		t.Errorf("left %+v", f.registryPackages())
	}

	if _, stderr, code := f.run(
		"",
		"skills",
		"remove",
		"pdf",
		"--harness",
		"claude-code",
		"--yes",
	); code != int(
		exit.NotFound,
	) ||
		!strings.Contains(stderr, "did not install the skill pdf in Claude Code") {
		t.Errorf("remove again = %d, %q", code, stderr)
	}

	before := f.read(".config/hep/gateway/install.json")

	if out := f.mustRun("", "skills", "remove", "pdf", "--dry-run"); !strings.Contains(out,
		"would remove: "+f.path(sharedSkill)) || strings.Contains(out, "notes") ||
		f.read(".config/hep/gateway/install.json") != before {
		t.Errorf("dry run: %s", out)
	}

	f.mustRun("", "skills", "remove", "--yes", "acme/skills:pdf")

	if f.exists(sharedSkill) || f.toolsWith("pdf") != "" || !f.exists(".agents/skills/notes") {
		t.Error("remove did not take pdf alone")
	}

	if _, stderr, code := f.run("", "skills", "remove", "--yes", "pdf"); code != int(exit.NotFound) {
		t.Errorf("remove of one not installed = %d, %q", code, stderr)
	}

	f.mustRun("", "skills", "remove", "--yes", "notes")

	if f.exists(".config/agnthub/config.yaml") {
		t.Error("the last one left agnthub's configuration changed")
	}
}

// TestSkillsNames: a name from two sources needs its source, a refused skill and
// one waiting for a review say why, and hepos's own come with the plugin.
func TestSkillsNames(t *testing.T) {
	t.Parallel()

	f, fake := moreSkillsFixture(t)
	rows := *fake.moreSkills.Load() + skillRow("pdf", "other/skills", lintCommit, `"state":"approved"`) +
		skillRow("hepos-todo", "hepdevorg/hep-plugins", lintCommit, `"state":"approved"`)
	fake.moreSkills.Store(&rows)

	for name, want := range map[string]struct {
		says string
		code exit.Code
	}{
		"pdf":         {"github.com/acme/skills:pdf, github.com/other/skills:pdf", exit.Usage},
		"deploy":      {"refused the skill deploy: a reviewer rejected it", exit.Blocked},
		"review":      {"The skill review is waiting for review", exit.Waiting},
		"hepos-brain": {"come with the hepos plugin; run `hep install --env qa`", exit.Blocked},
		"hepos-todo":  {"come with the hepos plugin; run `hep install --env qa`", exit.Blocked},
		"acme/skills": {"give each skill by its name, or as owner/repo:name", exit.Usage},
	} {
		if _, stderr, code := f.run("", "skills", "add", "--yes", name, "--harness", "codex"); code != int(want.code) ||
			!strings.Contains(stderr, want.says) || f.exists("tools.log") {
			t.Errorf("add %s = %d, %q; want %d, %q", name, code, stderr, want.code, want.says)
		}
	}

	out, stderr, code := f.run("", "skills", "add", "--yes", "review", "--harness", "codex", "--json")
	if code != int(exit.Waiting) || out != "" || !strings.Contains(stderr, `"state":"pending"`) ||
		!strings.Contains(stderr, `"code":"review_required"`) {
		t.Errorf("--json = %d, %q, %q", code, out, stderr)
	}

	f.mustRun("", "skills", "add", "--yes", "other/skills:pdf", "--harness", "codex")

	if _, stderr, code := f.run(
		"",
		"skills",
		"add",
		"acme/skills:pdf",
		"--harness",
		"codex",
		"--yes",
	); code != int(
		exit.Conflict,
	) ||
		!strings.Contains(stderr, "is installed from") {
		t.Errorf("the other source's pdf over it = %d, %q", code, stderr)
	}
}

// TestSkillsAlreadyThere: a skill of that name in a tool's own directory, not
// from hep, stays, and hep names it: the tool finds both.
func TestSkillsAlreadyThere(t *testing.T) {
	t.Parallel()

	f, _ := moreSkillsFixture(t)
	f.write(".codex/skills/pdf/SKILL.md", "mine")

	_, stderr, code := f.run("", "skills", "add", "--yes", "pdf", "--harness", "codex,opencode")
	if code != 0 || !strings.Contains(stderr,
		"pdf is also in ~/.codex/skills/pdf, not from hep; remove one of them") ||
		f.read(".codex/skills/pdf/SKILL.md") != "mine" {
		t.Errorf("add beside one = %d, %q", code, stderr)
	}
}

// TestSkillsAddJSON: the report has each entry, where it went and the commands,
// and a failure keeps it, with the error beside it.
func TestSkillsAddJSON(t *testing.T) {
	t.Parallel()

	f, _ := moreSkillsFixture(t)
	// With --json nothing prompts, also in a terminal.
	f.terminal = true

	report := f.shelf("skills", "add", "pdf", "--harness", "codex", "--dry-run")
	if len(report.Entries) != 1 || !report.Entries[0].Changed || report.Entries[0].State != "new" ||
		f.exists("tools.log") {
		t.Errorf("dry run reported %+v", report)
	}

	report = f.shelf("skills", "add", "--yes", "pdf", "--harness", "codex")
	if len(report.Entries) != 1 || !report.Entries[0].Changed ||
		strings.Join(report.Entries[0].Harnesses, " ") != "codex" {
		t.Errorf("add reported %+v", report)
	}

	f.env["FAKE_SKILLS_FAILS"] = "1"

	out, stderr, code := f.run("", "skills", "add", "--yes", "pdf", "lint", "--harness", "codex", "--json")
	if code != int(exit.Failure) || !strings.Contains(stderr, "install skill lint") {
		t.Fatalf("a failed add = %d, %q", code, stderr)
	}

	report = shelfReport{}
	if err := sonic.Unmarshal([]byte(out), &report); err != nil || len(report.Entries) != 2 ||
		report.Entries[0].Error != "" || report.Entries[1].Error == "" || report.Entries[1].Changed {
		t.Errorf("a failed add reported %v, %s", err, out)
	}
}

// TestSkillsRefuseOverrides: receipts record the compiled hosts, so a run with
// others changes nothing.
func TestSkillsRefuseOverrides(t *testing.T) {
	t.Parallel()

	f, _ := moreSkillsFixture(t)
	f.env["HEP_REGISTRY_API_URL"] = "http://127.0.0.1:1"

	for _, args := range [][]string{{"add", "pdf"}, {"update"}, {"remove", "pdf"}} {
		if _, stderr, code := f.run("", append([]string{"skills"}, args...)...); code != int(exit.Usage) ||
			!strings.Contains(stderr, "unset HEP_REGISTRY_API_URL first") {
			t.Errorf("skills %q = %d, %q", args, code, stderr)
		}
	}
}

// TestProjectPreviewTakesItsOwnFlags: a flag of the user-scope install next to
// --skill is refused, not ignored.
func TestProjectPreviewTakesItsOwnFlags(t *testing.T) {
	t.Parallel()

	f := nativeBundleFixture(t, nativeSkillBundle())

	for _, flags := range [][]string{{"--dry-run"}, {"--harness", "codex"}, {"--omp-profile", "work"}} {
		args := append([]string{
			"skills", "add", "acme/approved", "--skill", "binary-skill", "--agent", "claude-code", "-y",
		}, flags...)

		if _, stderr, code := f.run("", args...); code != int(exit.Usage) ||
			!strings.Contains(stderr, flags[0]+" does not work with --skill") || f.exists("project/skills-lock.json") {
			t.Errorf("%q = %d, %q", args, code, stderr)
		}
	}
}

// heposSkill makes hep's receipts say that pdf is one of hepos's own skills,
// installed by an earlier hep.
func (f *fixture) heposSkill() {
	f.t.Helper()

	from, to := f.registryURL+"/git/github.com/acme/skills.git", f.registryURL+"/git/github.com/hepdevorg/skills.git"

	f.editManifest(func(manifest *gateway.Manifest) {
		packages := manifest.Installs["registry/qa/agnthub"].Packages
		for i := range packages {
			if packages[i].Source == from {
				packages[i].Source = to
			}
		}
	})
	f.write(".agents/.skill-lock.json", strings.ReplaceAll(f.read(".agents/.skill-lock.json"), from, to))
}

// TestHeposSkillsAreNotManaged: hepos's own skills of an earlier hep are not in
// the list and no update brings them back, but remove takes them out.
func TestHeposSkillsAreNotManaged(t *testing.T) {
	t.Parallel()

	f, _ := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "--yes", "pdf", "--harness", "codex,claude-code")
	f.heposSkill()

	for _, entry := range f.shelf("skills", "list").Entries {
		if entry.Name == "pdf" && entry.Source != "github.com/acme/skills" || entry.Name == "hepos-brain" {
			t.Errorf("listed %+v", entry)
		}
	}

	if out := f.mustRun("", "skills", "update", "--yes"); !strings.Contains(out, "installed no skills") {
		t.Errorf("update: %q", out)
	}

	f.mustRun("", "skills", "remove", "--yes", "pdf")

	if len(f.registryPackages()) != 0 || f.exists(sharedSkill) {
		t.Errorf("remove left %+v", f.registryPackages())
	}
}

// TestInstallRemovesHeposSkills: `hep install` takes out, by hep's receipts,
// hepos's own skills an earlier hep installed, as the plugin brings them. While a
// tool it sets up reads the shared copy, that goes for every tool, also those
// without a plugin, and hep says so. Another approved skill stays, and so does a
// copy hep has no receipt for, which it names.
func TestInstallRemovesHeposSkills(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	writeExecutable(t, f.path("bin/cursor-agent"))
	f.login()
	f.mustRun("", "skills", "add", "--yes", "pdf", "--harness", "codex,claude-code,pi,cursor,hermes,openclaw")
	f.heposSkill()
	f.write(".codex/skills/hepos-gateway/SKILL.md", "copied by hand")

	runs := len(f.toolRuns())

	// Claude Code does not read the shared copy: only its link goes.
	f.mustRun("", "install", "--harness", "claude-code", "--yes")

	if got := f.toolsWith("pdf"); got != "codex cursor hermes openclaw pi" || registry.Exists(f.path(claudeSkill)) ||
		!f.exists(sharedSkill) {
		t.Errorf("after Claude Code hepos's skill is in %q", got)
	}

	_, stderr, code := f.run("", "install", "--harness", "codex", "--yes")
	if code != 0 || !strings.Contains(stderr,
		"hepos-gateway is also in ~/.codex/skills/hepos-gateway, not from hep; remove one of them") ||
		!strings.Contains(stderr, "hepos's own skill pdf is out of Pi, Cursor CLI, Hermes Agent, OpenClaw too") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if len(f.registryPackages()) != 0 || f.exists(sharedSkill) || f.exists(hermesSkill) ||
		!f.exists(".codex/skills/hepos-gateway/SKILL.md") || len(f.toolRuns()) != runs {
		t.Errorf("left %+v", f.registryPackages())
	}
}

// TestInstallRemovesHeposSkillsPastAnEditedOne: Hermes's copy that the person
// changed stays, and keeps no second one in the way of the plugin.
func TestInstallRemovesHeposSkillsPastAnEditedOne(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	f.login()
	f.mustRun("", "skills", "add", "--yes", "pdf", "--harness", "codex,hermes")
	f.heposSkill()
	f.write(hermesSkill+"/SKILL.md", "mine")
	f.mustRun("", "install", "--harness", "codex", "--yes")

	if f.exists(sharedSkill) || f.read(hermesSkill+"/SKILL.md") != "mine" {
		t.Errorf("left %+v", f.registryPackages())
	}

	if out := f.mustRun("", "install", "--harness", "codex", "--yes"); !strings.Contains(out, "already up to date") {
		t.Errorf("again: %s", out)
	}
}

// TestInstallRemovesHeposSkillsItReadsElsewhere: OpenCode reads Claude Code's
// skills, so with the plugin in OpenCode the skill there goes too.
func TestInstallRemovesHeposSkillsItReadsElsewhere(t *testing.T) {
	t.Parallel()

	f, _ := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "--yes", "pdf", "--harness", "claude-code")
	f.heposSkill()
	f.mustRun("", "install", "--harness", "opencode", "--yes")

	if registry.Exists(f.path(claudeSkill)) || len(f.registryPackages()) != 0 {
		t.Errorf("left %+v", f.registryPackages())
	}
}

// TestInstallNamesAnEditedHeposSkill: a hepos skill the person changed stays; the
// tool is up to date all the same. Every run, the first too, has one message for
// the copy: that it stays, why and how to remove it.
func TestInstallNamesAnEditedHeposSkill(t *testing.T) {
	t.Parallel()

	const note = "hep: hepos's own skill pdf stays in ~/.agents/skills/pdf beside the plugin's: it changed since hep " +
		"installed it; remove it with `rm -r ~/.agents/skills/pdf`\n"

	f, _ := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "--yes", "pdf", "--harness", "codex,pi,claude-code")
	f.heposSkill()
	f.write(sharedSkill+"/SKILL.md", "mine")

	for _, when := range []string{"first", "again"} {
		out, stderr, code := f.run("", "install", "--harness", "codex", "--yes")
		if code != 0 || strings.Count(stderr, "pdf") != 3 || !strings.Contains(stderr, note) ||
			f.read(sharedSkill+"/SKILL.md") != "mine" {
			t.Errorf("%s = %d, %q, %q", when, code, out, stderr)
		}

		if when == "again" && !strings.Contains(out, "already up to date") {
			t.Errorf("again: %s", out)
		}
	}
}

// TestSkillsUnderTwoSpellings: the Registry has an entry for each spelling of a
// repository's address, and hep one skill: the newest entry, or the one it
// installed from. The same name from another repository stays another skill.
func TestSkillsUnderTwoSpellings(t *testing.T) {
	t.Parallel()

	f, fake := moreSkillsFixture(t)
	// Newest first, as the Registry lists them.
	rows := skillRow("guide", "Acme/Skills", newerCommit, `"state":"approved"`) +
		skillRow("guide", "acme/skills.git", lintCommit, `"state":"approved"`) +
		skillRow("lint", "acme/tools", lintCommit, `"state":"approved"`) +
		skillRow("lint", "other/tools", lintCommit, `"state":"approved"`)
	fake.moreSkills.Store(&rows)

	listed := func() (guides []string, lints int) {
		t.Helper()

		for _, e := range f.shelf("skills", "list").Entries {
			switch e.Name {
			case "guide":
				guides = append(guides, e.Source+" "+e.State)
			case "lint":
				lints++
			}
		}

		return guides, lints
	}

	if guides, lints := listed(); !slices.Equal(guides, []string{"github.com/Acme/Skills new"}) || lints != 2 {
		t.Errorf("listed %q and lint %d times", guides, lints)
	}

	f.mustRun("", "skills", "add", "acme/skills:guide", "--harness", "codex", "--yes")
	f.skillNamed("guide", newerCommit)

	// Another spelling the Registry adds later does not take it over.
	rows = skillRow("guide", "ACME/skills", strings.Repeat("7", 40), `"state":"approved"`) + rows
	fake.moreSkills.Store(&rows)

	if guides, _ := listed(); !slices.Equal(guides, []string{"github.com/Acme/Skills up_to_date"}) {
		t.Errorf("installed, listed %q", guides)
	}

	f.mustRun("", "skills", "update", "guide", "--yes")
	f.mustRun("", "skills", "add", "guide", "--harness", "pi", "--yes")
	f.skillNamed("guide", newerCommit)

	if got := f.toolsWith("guide"); got != "codex pi" {
		t.Errorf("guide is in %q", got)
	}

	f.mustRun("", "skills", "remove", "acme/skills:guide", "--yes")

	if got := f.toolsWith("guide"); got != "" {
		t.Errorf("guide stays in %q", got)
	}
}

// skillNamed fails unless the shared copy of skill name is at commit.
func (f *fixture) skillNamed(name, commit string) {
	f.t.Helper()

	if got := f.read(".agents/skills/" + name + "/SKILL.md"); got != name+" at "+commit+"\n" {
		f.t.Errorf("the shared copy is %q, want %s", got, commit)
	}
}

// TestSkillsListWithAStoredKey: without a sign-in the list uses the Registry key
// an install stored; a sign-in goes first.
func TestSkillsListWithAStoredKey(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)

	if _, _, code := f.run("", "skills", "list"); code != int(exit.Auth) {
		t.Errorf("with neither = %d", code)
	}

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf", "--harness",
		"codex"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if out := f.mustRun("", "skills", "list"); !strings.Contains(out, "up to date in Codex") {
		t.Errorf("list: %s", out)
	}

	f.login()

	before := len(listOf(&fake.seen))

	f.mustRun("", "skills", "list")

	for _, auth := range listOf(&fake.seen)[before:] {
		if !f.issuer.validAccess(auth, registryAudience) {
			t.Error("signed in, the list used the key")
		}
	}
}

// TestToolOutputOnlyWhenTheyFail: what the pinned tools write, their banner too,
// shows only when one fails, without its escape sequences.
func TestToolOutputOnlyWhenTheyFail(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.login()

	for _, args := range [][]string{
		{"skills", "add", "pdf", "--harness", "codex", "--yes"},
		{"skills", "add", "--subagent", "reviewer", "--harness", "claude-code", "--yes"},
		{"uninstall", "--yes"},
	} {
		if out, stderr, code := f.run("", args...); code != 0 || strings.Contains(out+stderr, "banner") {
			t.Errorf("%q = %d, %q, %q", args, code, out, stderr)
		}
	}

	f.env["FAKE_SKILLS_FAILS"] = "1"

	if _, stderr, code := f.run("", "skills", "add", "pdf", "--harness", "codex", "--yes"); code == 0 ||
		!strings.Contains(stderr, "\n  fake skills banner\n") || !strings.Contains(stderr, "\n  error: ") {
		t.Errorf("a failed one = %d, %q", code, stderr)
	}
}

// TestSubagentRemove: `hep skills remove --subagent` takes the agent out of one tool, then
// out of the rest, with agnthub's configuration back once nothing is left;
// another agent stays.
func TestSubagentRemove(t *testing.T) {
	t.Parallel()

	const inClaude, inCopilot = ".claude/agents/reviewer.md", ".copilot/agents/reviewer.agent.md"

	f, _ := newRegistryFixture(t)
	f.login()
	f.mustRun(
		"",
		"skills",
		"add",
		"--yes",
		"--subagent",
		"reviewer",
		"--subagent",
		"greeter",
		"--harness",
		"claude-code,copilot",
	)
	f.mustRun("", "logout")

	report := f.shelf("skills", "remove", "--yes", "--subagent", "reviewer", "--harness", "copilot")
	if report.Removal == nil || len(report.Removal.Removed) != 1 || report.Removal.Removed[0].Name != "reviewer" ||
		strings.Join(report.Removal.Removed[0].Harnesses, " ") != "copilot" {
		t.Errorf("remove reported %+v", report)
	}

	if f.exists(inCopilot) || !f.exists(inClaude) || f.toolsWith("reviewer") != "claude-code" {
		t.Errorf("left in %q", f.toolsWith("reviewer"))
	}

	f.write(inClaude, "mine")

	if _, stderr, code := f.run("", "skills", "remove", "--yes", "--subagent", "reviewer"); code != int(exit.Blocked) ||
		!strings.Contains(stderr, "changed since hep installed it") || f.read(inClaude) != "mine" {
		t.Errorf("remove of an edited agent = %d, %q", code, stderr)
	}

	f.write(inClaude, "agent reviewer at "+agentCommit+"\n")
	f.mustRun("", "skills", "remove", "--yes", "--subagent", "reviewer")

	if f.exists(inClaude) || f.toolsWith("reviewer") != "" || f.toolsWith("greeter") != "claude-code copilot" {
		t.Errorf("left %+v", f.registryPackages())
	}

	f.mustRun("", "skills", "remove", "--yes", "--subagent", "greeter")

	if f.exists(".claude/agents/greeter.md") || f.exists(".config/agnthub/config.yaml") ||
		len(f.registryPackages()) != 0 {
		t.Errorf("left %+v", f.registryPackages())
	}
}

// TestAgentSkillIsOneCopy: a skill an agent requires in Claude Code and another
// tool is one copy in ~/.agents/skills, to which Claude Code's links. Taking the
// agent out of the other tool leaves Claude Code its skill, and nothing is left
// once the agent is gone.
func TestAgentSkillIsOneCopy(t *testing.T) {
	t.Parallel()

	const shared, inClaude = ".agents/skills/fixture-greeter", ".claude/skills/fixture-greeter"

	f, _ := newRegistryFixture(t)
	f.login()

	linked := func(when string) {
		t.Helper()

		if f.realDirectory(shared); !registry.LinksTo(f.path(inClaude), f.path(shared)) {
			t.Errorf("%s, Claude Code has a second copy", when)
		}
	}

	f.mustRun("", "skills", "add", "--yes", "--subagent", "greeter", "--harness", "claude-code")
	f.realDirectory(inClaude)

	if f.exists(shared) {
		t.Error("a shared copy nobody reads")
	}

	f.mustRun("", "skills", "add", "--yes", "--subagent", "greeter", "--harness", "copilot")
	linked("added to a second tool")
	f.mustRun("", "skills", "remove", "--yes", "--subagent", "greeter", "--harness", "copilot")
	linked("removed from the second tool")
	f.mustRun("", "skills", "add", "--yes", "--subagent", "greeter", "--harness", "copilot")
	linked("added again")

	// An earlier hep left both: an update links them.
	if err := os.Remove(f.path(inClaude)); err != nil {
		t.Fatal(err)
	}

	f.write(inClaude+"/SKILL.md", "fixture-greeter\n")
	f.mustRun("", "skills", "update", "--subagent", "all", "--yes")
	linked("updated")

	// One the person changed is theirs.
	if err := os.Remove(f.path(inClaude)); err != nil {
		t.Fatal(err)
	}

	f.write(inClaude+"/SKILL.md", "mine")
	f.mustRun("", "skills", "update", "--subagent", "all", "--yes")

	if f.read(inClaude+"/SKILL.md") != "mine" {
		t.Error("the update replaced a skill the person changed")
	}

	f.write(inClaude+"/SKILL.md", "fixture-greeter\n")
	f.mustRun("", "skills", "update", "--subagent", "all", "--yes")
	f.mustRun("", "skills", "remove", "--yes", "--subagent", "greeter", "--harness", "claude-code")
	f.realDirectory(shared)

	if registry.Exists(f.path(inClaude)) {
		t.Error("Claude Code keeps the skill")
	}

	f.mustRun("", "skills", "remove", "--yes", "--subagent", "greeter")

	if f.exists(shared) || len(f.registryPackages()) != 0 {
		t.Errorf("left %+v", f.registryPackages())
	}
}

// TestSkillsAskFirst: where nobody can be asked, a command that changes something
// needs --yes, also with --json in a terminal; a dry run and the list do not.
func TestSkillsAskFirst(t *testing.T) {
	t.Parallel()

	f, _ := moreSkillsFixture(t)
	f.mustRun("", "skills", "add", "pdf", "--harness", "codex", "--yes")
	f.mustRun("", "skills", "add", "--subagent", "reviewer", "--harness", "claude-code", "--yes")

	before := f.read(".config/hep/gateway/install.json") + strings.Join(f.toolRuns(), "\n")

	changes := [][]string{{"skills", "update"}, {"skills", "update", "--subagent=all"}}
	for _, name := range []string{"pdf", "--subagent=reviewer"} {
		changes = append(changes, []string{"skills", "add", name, "--harness", "claude-code"},
			[]string{"skills", "update", name}, []string{"skills", "remove", name},
			[]string{"skills", "remove", name, "--json"})
	}

	for _, args := range changes {
		f.terminal = slices.Contains(args, "--json")

		if out, stderr, code := f.run("", args...); code != int(exit.Usage) || out != "" ||
			!strings.Contains(stderr, "add --yes after the person agreed") {
			t.Errorf("%q = %d, %q, %q", args, code, out, stderr)
		}

		f.terminal = false
		f.mustRun("", append(args, "--dry-run")...)
	}

	f.mustRun("", "skills", "list")

	if f.read(".config/hep/gateway/install.json")+strings.Join(f.toolRuns(), "\n") != before {
		t.Error("a refused command changed something")
	}
}

// TestAgentSkillInTwoVersions: agnthub installs a required skill at its version of
// today and keeps the one another tool has. hep leaves one copy, the newer.
func TestAgentSkillInTwoVersions(t *testing.T) {
	t.Parallel()

	const shared, inClaude = ".agents/skills/fixture-greeter", ".claude/skills/fixture-greeter"

	for _, tools := range [][2]string{{"claude-code", "copilot"}, {"copilot", "claude-code"}} {
		f, _ := newRegistryFixture(t)
		f.login()
		f.mustRun("", "skills", "add", "--subagent", "greeter", "--harness", tools[0], "--yes")
		f.env["FAKE_DEPENDENCY_VERSION"] = " 2"
		f.mustRun("", "skills", "add", "--subagent", "greeter", "--harness", tools[1], "--yes")

		if !registry.LinksTo(f.path(inClaude), f.path(shared)) || f.read(shared+"/SKILL.md") != "fixture-greeter 2\n" {
			t.Errorf("%v: two copies, or the older one", tools)
		}

		f.mustRun("", "skills", "remove", "--subagent", "greeter", "--yes")

		if registry.Exists(f.path(inClaude)) || f.exists(shared) || len(f.registryPackages()) != 0 {
			t.Errorf("%v: left %+v", tools, f.registryPackages())
		}
	}
}

// TestAgentSkillInstalledByName: a skill installed by name that an agent in Claude
// Code requires too is one copy, which stays for the agent when the skill is
// removed by name.
func TestAgentSkillInstalledByName(t *testing.T) {
	t.Parallel()

	const shared, inClaude = ".agents/skills/fixture-greeter", ".claude/skills/fixture-greeter"

	f, fake := moreSkillsFixture(t)
	rows := skillRow("fixture-greeter", "acme/skills", skillCommit, `"state":"approved"`)
	fake.moreSkills.Store(&rows)

	f.env["FAKE_DEPENDENCY_VERSION"] = " 2"

	f.mustRun("", "skills", "add", "fixture-greeter", "--harness", "codex", "--yes")
	f.mustRun("", "skills", "add", "--subagent", "greeter", "--harness", "claude-code", "--yes")

	byName := "fixture-greeter at " + skillCommit + "\n"
	if !registry.LinksTo(f.path(inClaude), f.path(shared)) || f.read(shared+"/SKILL.md") != byName {
		t.Error("two copies, or not the approved one")
	}

	f.mustRun("", "skills", "remove", "fixture-greeter", "--yes")

	if !registry.LinksTo(f.path(inClaude), f.path(shared)) || f.read(inClaude+"/SKILL.md") != byName {
		t.Error("the agent lost its skill")
	}

	f.mustRun("", "skills", "remove", "--subagent", "greeter", "--yes")

	if registry.Exists(f.path(inClaude)) || f.exists(shared) || len(f.registryPackages()) != 0 {
		t.Errorf("left %+v", f.registryPackages())
	}
}
