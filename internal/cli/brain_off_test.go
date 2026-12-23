package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const brainOffMessage = "Brain is off in this repository: .brain.yaml has `enabled: false`"

// turnedOff requires that the checkout has the opt-out and nothing else of
// Brain's.
func (f *brainSetupFixture) turnedOff() {
	f.t.Helper()

	if got := f.read("hep-cli/.brain.yaml"); !strings.HasSuffix(got, "version: 1\nenabled: false\n") {
		f.t.Errorf(".brain.yaml = %q", got)
	}

	for _, name := range []string{"AGENTS.md", ".gitignore", ".brain.local.yaml", "CLAUDE.local.md", "docs"} {
		if f.exists("hep-cli/" + name) {
			f.t.Errorf("turning Brain off wrote %s", name)
		}
	}
}

// TestInstallNeverOffersBrainAgain: "Never in this repository" writes the
// opt-out, after which neither the install nor any Brain command touches the
// repository.
func TestInstallNeverOffersBrainAgain(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.login()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")

	term := f.openTTY()
	done := term.start(f.fixture, "install", "gateway", "--harness", "claude-code")
	term.expect("Initialize hep brain in")
	term.expect("Never in this repository")
	term.keys("3" + keyEnter)
	term.expect(
		"hep: wrote .brain.yaml with `enabled: false`, which turns Brain off here. Commit it to keep Brain off " +
			"in other branches and clones too",
	)
	term.end(done, exit.OK)
	f.turnedOff()

	f.tty, f.terminal = nil, true

	if _, stderr, code := f.run("", "install", "gateway", "--harness", "claude-code"); code != 0 ||
		strings.Contains(stderr, "Brain") {
		t.Errorf("a later install: exit %d: %s", code, stderr)
	}

	before := f.snapshot()

	for _, args := range [][]string{
		{"init"}, {"init", "--project", "hep-cli"}, {"sync"}, {"sync", "--check"}, {"sync", "--dry-run"},
	} {
		if _, stderr, code := f.run("", append([]string{"brain"}, args...)...); code != int(exit.Blocked) ||
			!strings.Contains(stderr, brainOffMessage) {
			t.Errorf("%v: exit %d: %s", args, code, stderr)
		}
	}

	assertSame(t, before, f.snapshot(), "Brain commands in a repository that turned it off")

	report := f.mustRun("", "doctor", "--harness", "omp", "--json")
	if !strings.Contains(report, `{"id":"brain.config","state":"skipped","reason":"not_configured"`) {
		t.Errorf("hep doctor = %s", report)
	}
}

// TestInstallCannotTurnBrainOff: a "never" that cannot be written says how to
// do it by hand, not how to set Brain up; one that somebody else wrote
// meanwhile is as good.
func TestInstallCannotTurnBrainOff(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.login()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")

	never := func(meanwhile func(), says string) {
		t.Helper()

		term := f.openTTY()
		done := term.start(f.fixture, "install", "gateway", "--harness", "claude-code")
		term.expect("Never in this repository")
		meanwhile()
		term.keys("3" + keyEnter)
		term.expect(says)

		if seen := term.end(done, exit.OK); strings.Contains(squash(seen), squash("run `hep brain init")) {
			t.Errorf("hep advised to set Brain up after a never:\n%s", seen)
		}
	}

	never(func() { f.chmod(f.path("hep-cli"), 0o500) }, "hep: Brain was not turned off here: could not write Brain "+
		"checkout files. To turn Brain off here yourself, commit a .brain.yaml with the lines `version: 1` and "+
		"`enabled: false`")
	f.chmod(f.path("hep-cli"), 0o700)
	f.untouched("a never that could not be written")

	never(func() { f.write("hep-cli/.brain.yaml", "version: 1\nenabled: false\n") },
		"hep: Brain is already off in this repository")
	f.turnedOff()
}

// TestBrainEnabled: only the boolean false turns Brain off, whatever else the
// file selects, and a file that cannot be read as a configuration is still
// refused as one.
func TestBrainEnabled(t *testing.T) {
	t.Parallel()

	const selected = "project: hep-cli\ninclude:\n  - scope: /company\n"

	for config, want := range map[string]struct {
		says string
		code exit.Code
	}{
		"version: 1\nenabled: false\n" + selected: {brainOffMessage, exit.Blocked},
		"version: 1\nenabled: true\n" + selected:  {"", exit.OK},
		"version: 1\nenabled: no\n":               {"invalid .brain.yaml", exit.Usage},
		"version: 1\nenabled: \"false\"\n":        {"invalid .brain.yaml", exit.Usage},
		"version: 2\nenabled: false\n":            {"invalid .brain.yaml", exit.Usage},
		"version: 1\nenabled: true\n":             {"invalid .brain.yaml", exit.Usage},
	} {
		f := newBrainSetup(t, "hep-cli")
		f.write("hep-cli/.brain.yaml", config)
		f.login()

		if _, stderr, code := f.run("", "brain", "sync"); code != int(want.code) ||
			!strings.Contains(stderr, want.says) {
			t.Errorf("%q: exit %d: %s", config, code, stderr)
		}
	}
}

// TestInstallWithoutBrain: --no-brain leaves the question out, in private and
// public repositories, without writing anything.
func TestInstallWithoutBrain(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.origin("\turl = https://github.com/acme/site.git\n")
	f.login()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")

	gitHub := f.serveGitHub(http.StatusOK)
	f.terminal = true

	for _, args := range [][]string{
		{"install", "gateway", "--harness", "claude-code", "--no-brain"},
		{"install", "--harness", "claude-code", "--no-brain"},
	} {
		// "2 3" and Enter leave only the Gateway of the products to pick.
		_, stderr, code := f.run("2 3\n\n", args...)
		if code != 0 || strings.Contains(stderr, "turn Brain off") || strings.Contains(stderr, "Initialize hep brain") {
			t.Errorf("%v: exit %d: %s", args, code, stderr)
		}
	}

	if asked := listOf(&gitHub.asked); len(asked) != 0 {
		t.Errorf("hep asked GitHub for %q", asked)
	}

	f.untouched("--no-brain")
}
