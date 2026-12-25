package cli_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/charmbracelet/x/ansi"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

const (
	manifestFile = ".config/hep/gateway/install.json"
	choicesFile  = ".config/hep/gateway/choices.json"
)

// withEveryTool adds the tools hep installs only the plugin into, and the git
// Kiro's install needs.
func (f *fixture) withEveryTool() {
	f.t.Helper()

	// Kiro's clone goes into TMPDIR.
	if err := os.MkdirAll(f.path("tmp"), 0o700); err != nil {
		f.t.Fatal(err)
	}

	for _, name := range []string{"agy", "kiro-cli", "git", "grok"} {
		writeExecutable(f.t, f.path("bin/"+name))
	}
}

// onlyTools takes every other tool off PATH.
func (f *fixture) onlyTools(names ...string) {
	f.t.Helper()

	for _, name := range []string{"omp", "claude", "codex", "opencode", "pi", "copilot"} {
		if !slices.Contains(names, name) {
			if err := os.Remove(f.path("bin/" + name)); err != nil {
				f.t.Fatal(err)
			}
		}
	}
}

type setupReport struct {
	Env       string `json:"env"`
	Auth      string `json:"auth"`
	Harnesses []struct {
		ID      string   `json:"id"`
		Profile string   `json:"profile"`
		Auth    string   `json:"auth"`
		State   string   `json:"state"`
		Error   string   `json:"error"`
		Files   []string `json:"files"`
		Removed []string `json:"removed"`
		Plugin  *struct {
			Installed bool `json:"installed"`
			Changed   bool `json:"changed"`
			// RemoveWith is an uninstall's, for a plugin that stays.
			RemoveWith []string `json:"remove_with"`
		} `json:"plugin"`
		Changed bool `json:"changed"`
	} `json:"harnesses"`
	DryRun bool `json:"dry_run"`
}

// setupJSON reads the one document an install or uninstall printed.
func setupJSON(t *testing.T, stdout string) setupReport {
	t.Helper()

	var report setupReport
	if err := sonic.ConfigStd.UnmarshalFromString(stdout, &report); err != nil {
		t.Fatalf("not one document: %v\n%s", err, stdout)
	}

	return report
}

// TestInstallNeedsAChoice: without a terminal, --harness or --yes, install and
// uninstall change nothing and name both.
func TestInstallNeedsAChoice(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()

	for _, args := range [][]string{{"install"}, {"uninstall"}, {"install", "--dry-run"}} {
		_, stderr, code := f.run("", args...)
		if code != int(exit.Usage) || !strings.Contains(stderr, "--harness") || !strings.Contains(stderr, "--yes") {
			t.Errorf("%v = %d, %q", args, code, stderr)
		}
	}

	// With --json nobody answers, also in a terminal.
	f.terminal = true

	if stdout, stderr, code := f.run("\n", "install", "--json"); code != int(exit.Usage) || stdout != "" ||
		!strings.HasPrefix(stderr, `{"error":{"code":"usage"`) {
		t.Errorf("install --json = %d, %q, %q", code, stdout, stderr)
	}

	assertSame(t, before, f.snapshot(), "a run without a choice")
}

// TestOldSpellingsChangeNothing: a command from before one `hep install`, or
// any other word, never starts the full install, and is not repeated.
func TestOldSpellingsChangeNothing(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "install", "--yes", "--harness", "omp")

	before := f.snapshot()

	for verb, now := range map[string]string{
		"install":   "hep install sets up everything now; run `hep install --env qa`",
		"uninstall": "hep uninstall takes everything out now; run `hep uninstall --env qa`",
	} {
		for _, word := range []string{"gateway", "hepm", "registry", "brain", "hep_pastedsecret"} {
			_, stderr, code := f.run("", verb, word, "--yes")
			if code != int(exit.Usage) || !strings.Contains(stderr, now) || strings.Contains(stderr, "pastedsecret") {
				t.Errorf("%s %s = %d, %q", verb, word, code, stderr)
			}
		}
	}

	assertSame(t, before, f.snapshot(), "an old spelling")
}

// TestInstallRefusesBeforeAsking: bad flags are refused before the list.
func TestInstallRefusesBeforeAsking(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"install", "--env", "nope"},
		{"install", "--auth", "other"},
		{"install", "--key-stdin"},
		{"install", "--harness", "typo"},
		{"install", "--no-plugin"},
		{"install", "--auth", "key", "--key-stdin", "--harness", "omp"},
	} {
		f := newFixture(t)
		f.terminal = true
		before := f.snapshot()

		_, stderr, code := f.run(testKey+"\n", args...)
		if code != int(exit.Usage) || strings.Contains(stderr, "Set up hepos") || f.keyStored() {
			t.Fatalf("%v = %d, %q", args, code, stderr)
		}

		assertSame(t, before, f.snapshot(), strings.Join(args, " "))
	}
}

// TestInstallSetsUpEveryTool: each tool gets its models and the plugin with its
// own commands; a second run finds nothing to do and starts no command; an
// uninstall takes all of it back.
func TestInstallSetsUpEveryTool(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withEveryTool()
	f.login()
	before := f.snapshot()

	stdout := f.mustRun("", "install", "--yes")

	for _, name := range []string{
		"omp", "Claude Code", "Codex", "OpenCode", "Pi", "Copilot CLI", "Grok Build", "Antigravity", "Kiro",
	} {
		if !strings.Contains(squash(stdout), squash("+ "+name+" installed")) {
			t.Errorf("no line for %s in:\n%s", name, stdout)
		}
	}

	for _, want := range []string{"Restart them. Then sign in once inside:", "omp and Pi   /login", "OpenCode     /connect"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("no %q in:\n%s", want, stdout)
		}
	}

	if strings.Contains(stdout, f.home) || strings.Contains(stdout, "~/") {
		t.Errorf("the summary names files:\n%s", stdout)
	}

	for _, want := range []string{
		"omp plugin install hep-qa@hepos", "claude plugin install hep-qa@hepos", "codex plugin add hep-qa@hepos",
		"opencode plugin add github:hepdevorg/hep-plugins", "pi install git:github.com/hepdevorg/hep-plugins@pi-qa",
		"copilot plugin install hep-qa@hepos", "agy plugin install https://github.com/hepdevorg/hep-plugins",
		"kiro-cli powers install", "grok plugin install hepdevorg/hep-plugins#grok/hep-qa --trust",
	} {
		if !f.ranMatching(want) {
			t.Errorf("never ran %q: %q", want, *f.ran)
		}
	}

	if !f.exists(".omp/agent/"+ompExtension) || !f.exists(copilotFile) {
		t.Error("the models are missing")
	}

	installed := f.snapshot()
	*f.ran = nil

	stdout = f.mustRun("", "install", "--yes")
	if strings.Count(stdout, "already up to date") != 9 || strings.Contains(stdout, "Restart") || len(*f.ran) != 0 {
		t.Errorf("a second install ran %q and says:\n%s", *f.ran, stdout)
	}

	assertSame(t, installed, f.snapshot(), "a second install")

	report := setupJSON(t, f.mustRun("", "uninstall", "--yes", "--json"))
	if len(report.Harnesses) != 9 {
		t.Errorf("uninstall reports %+v", report.Harnesses)
	}

	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall")
}

// TestInstallKeepsThePersonsPlugin: hep moves a plugin from its former
// repository, but uninstall leaves one it did not install itself.
func TestInstallKeepsThePersonsPlugin(t *testing.T) {
	t.Parallel()

	const settings = ".pi/agent/settings.json"

	f := newFixture(t)
	f.write(settings, `{"packages":["git:github.com/`+formerRepo+`@pi-qa"]}`+"\n")

	if stdout := f.mustRun("", "install", "--yes", "--harness", "pi"); !strings.Contains(stdout, "Pi  updated") {
		t.Errorf("a move says:\n%s", stdout)
	}

	if got := f.read(settings); !strings.Contains(got, pluginRepo) || strings.Contains(got, formerRepo+"@") {
		t.Fatalf("Pi has %s", got)
	}

	f.mustRun("", "uninstall", "--yes", "--harness", "pi")

	if !strings.Contains(f.read(settings), pluginRepo) || f.exists(".pi/agent/extensions") {
		t.Fatalf("uninstall left %s", f.read(settings))
	}
}

// TestInstallStateIgnoresHepsVersion: an install another hep wrote is up to
// date while hep would write the same, in install and in status; a change of the
// models is an update.
func TestInstallStateIgnoresHepsVersion(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "claude-code")
	f.editManifest(func(manifest *gateway.Manifest) {
		manifest.Installs["gateway/qa/claude-code"].HepVersion = "v0.0.1"
	})

	dry := []string{"install", "--yes", "--harness", "claude-code", "--dry-run", "--json"}

	report := setupJSON(t, f.mustRun("", dry...)).Harnesses[0]
	if report.State != "up_to_date" || report.Changed || len(report.Files) != 0 || report.Plugin == nil ||
		report.Plugin.Changed || !report.Plugin.Installed {
		t.Errorf("a dry run with nothing to do = %+v", report)
	}

	if stdout := f.mustRun("", "install", "--yes", "--harness", "claude-code", "--dry-run"); stdout !=
		"Nothing to change.\n" {
		t.Errorf("its text = %q", stdout)
	}

	if stdout := f.mustRun("", "status", "--json"); strings.Contains(stdout, `"outdated":true`) {
		t.Errorf("status calls it outdated: %s", stdout)
	}

	f.models = strings.Replace(claudeModelList, `"claude-haiku-5"`, `"claude-haiku-9"`, 1)

	report = setupJSON(t, f.mustRun("", dry...)).Harnesses[0]
	if report.State != "update" || !report.Changed ||
		!slices.Equal(report.Files, []string{f.path(claudeSettingsFile)}) {
		t.Errorf("a dry run with new models = %+v", report)
	}

	if stdout := f.mustRun("", "status"); !strings.Contains(stdout, "update available; run `hep install --env qa`") {
		t.Errorf("status:\n%s", stdout)
	}
}

// TestInstallDryRunNamesEveryFile: the files hep would create, change or remove,
// also those of its own hepm server, and the tools' commands; it changes nothing.
func TestInstallDryRunNamesEveryFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.hadHepm("login", "omp")
	before := f.snapshot()

	report := setupJSON(t, f.mustRun("", "install", "--harness", "omp", "--dry-run", "--json"))
	entry := report.Harnesses[0]

	if !report.DryRun || entry.State != "new" || !entry.Changed || !entry.Plugin.Changed || entry.Plugin.Installed ||
		!slices.Contains(entry.Files, f.path(".omp/agent/mcp.json")) ||
		!slices.Contains(entry.Files, f.path(".omp/agent/"+ompExtension)) {
		t.Errorf("dry run = %+v", report)
	}

	stdout := f.mustRun("", "install", "--harness", "omp", "--dry-run")
	if !strings.Contains(stdout, "+++ ") || !strings.Contains(stdout, "would run: omp plugin install hep-qa@hepos") {
		t.Errorf("the text of a dry run:\n%s", stdout)
	}

	assertSame(t, before, f.snapshot(), "a dry run")
}

// TestInstallNoPlugin: --no-plugin sets up the models of the named tools: it
// neither reads nor changes a plugin, and leaves hep's own hepm server and
// Claude Code's permissions.
func TestInstallNoPlugin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withEveryTool()
	f.hadHepm("login", "omp", "claude-code")

	// A state hep could not read.
	f.write(".omp/marketplaces.json", "not JSON")

	stdout, stderr, code := f.run("", "install", "--no-plugin", "--json", "--yes", "--harness", "omp,claude-code")
	if code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	for _, entry := range setupJSON(t, stdout).Harnesses {
		if entry.State != "new" || !entry.Changed || entry.Plugin != nil {
			t.Errorf("%+v", entry)
		}
	}

	if len(*f.ran) != 0 || strings.Contains(stderr, "Brain") ||
		!strings.Contains(f.read(".omp/agent/mcp.json"), "hepm-qa") ||
		!strings.Contains(f.read(".claude.json"), "hepm-qa") {
		t.Errorf("ran %q, said %q", *f.ran, stderr)
	}

	if settings := f.read(claudeSettingsFile); !strings.Contains(settings, "apiKeyHelper") ||
		strings.Contains(settings, "hepos\"") || strings.Contains(settings, "enabledPlugins") {
		t.Errorf("Claude Code's settings:\n%s", settings)
	}

	stdout = f.mustRun("", "install", "--no-plugin", "--dry-run", "--json", "--harness", "omp,claude-code")
	for _, entry := range setupJSON(t, stdout).Harnesses {
		if entry.State != "up_to_date" || entry.Changed || len(entry.Files) != 0 || entry.Plugin != nil {
			t.Errorf("again: %+v", entry)
		}
	}

	if _, stderr, code := f.run("", "install", "--no-plugin", "--harness", "kiro"); code != int(exit.Blocked) {
		t.Errorf("a tool without models = %d, %q", code, stderr)
	}
}

// TestInstallNoPluginKeepsTheOneThere: models alone leave what an earlier
// install wrote about the plugin.
func TestInstallNoPluginKeepsTheOneThere(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "install", "--yes", "--harness", "claude-code")

	settings := f.read(claudeSettingsFile)
	if !strings.Contains(settings, "enabledPlugins") {
		t.Fatalf("the plugin is not enabled:\n%s", settings)
	}

	f.mustRun("", "install", "--no-plugin", "--yes", "--harness", "claude-code")

	if got := f.read(claudeSettingsFile); got != settings {
		t.Errorf("settings are now\n%s", got)
	}

	f.mustRun("", "uninstall", "--yes")

	if f.exists(claudeSettingsFile) {
		t.Errorf("uninstall left\n%s", f.read(claudeSettingsFile))
	}
}

// TestInstallFailureStaysInItsTool: a tool that fails does not stop the others;
// hep names it with the command to run and ends with its code, and with --json
// the whole report is on stdout and the error on stderr.
func TestInstallFailureStaysInItsTool(t *testing.T) {
	t.Parallel()

	fails := func(f *fixture) {
		f.onHarness = func(name string, _ []string) error {
			if name == "pi" {
				return errors.New("could not clone")
			}

			return nil
		}
	}

	f := newFixture(t)
	fails(f)

	stdout, stderr, code := f.run("", "install", "--yes", "--harness", "pi,omp")
	if code != int(exit.Failure) || !strings.Contains(stdout, "x Pi ") || !strings.Contains(stdout, "+ omp ") ||
		!strings.Contains(stdout, "could not clone") || !strings.Contains(stderr, "hep install --harness pi --env qa") {
		t.Errorf("install = %d, %q, %q", code, stdout, stderr)
	}

	f = newFixture(t)
	fails(f)

	stdout, stderr, code = f.run("", "install", "--yes", "--json", "--harness", "pi,omp")
	report := setupJSON(t, stdout)

	if code != int(exit.Failure) || len(report.Harnesses) != 2 ||
		!strings.Contains(report.Harnesses[0].Error, "could not clone") || report.Harnesses[1].Error != "" ||
		!report.Harnesses[1].Changed || !strings.Contains(stderr, `{"error":{"code":"failure"`) {
		t.Errorf("install --json = %d, %q, %q", code, stdout, stderr)
	}

	// Nothing was planned: stdout stays empty.
	stdout, stderr, code = f.run("", "install", "--yes", "--json", "--harness", "omp", "--omp-profile", "nope")
	if code != int(exit.NotFound) || stdout != "" || !strings.Contains(stderr, `{"error":{"code":"not_found"`) {
		t.Errorf("a refusal --json = %d, %q, %q", code, stdout, stderr)
	}
}

// TestInstallListInATerminal: the list has a row per tool and omp profile, with
// what a run would do to it; one question follows; what the person leaves out
// stays out of later runs until they name it.
func TestInstallListInATerminal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onlyTools("omp", "claude", "pi")
	writeExecutable(t, f.path("bin/cursor-agent"))
	f.withOMPProfiles()
	f.mustRun("", "install", "--yes", "--harness", "omp")

	term := f.openTTY()
	f.env["LANG"] = "C.UTF-8"

	done := term.start(f, "install", "--no-brain")
	term.expect("Set up hepos QA in:")
	term.expect("❯ ◉ ✓ omp")
	term.expect("up to date")

	// Another profile has hepos, so these start unticked.
	term.expect("○ + omp · home")
	term.expect("new")
	term.expect("○ + omp · work")
	term.expect("◉ + Claude Code")
	term.expect("◉ + Pi")
	term.expect("Cursor CLI: install the hepos plugin yourself: " +
		"https://github.com/hepdevorg/hep-plugins#install")
	term.expect("↑/↓ move · space choose · enter continue")
	term.keys("3" + "5" + keyEnter)
	term.expect("Each tool gets your hepos models, tools (hepm) and skills.")
	term.expect("Claude Code will also read Brain without asking you each time.")
	term.expect("Your own settings stay. `hep uninstall` puts everything back.")
	term.expect("Continue?")
	term.keys("y")
	term.expect("To sign hep in to")

	if code := term.exit(done); code != 0 {
		t.Fatalf("install = %d:\n%s", code, ansi.Strip(term.seen))
	}

	if !f.exists(".omp/profiles/work/agent/"+ompExtension) || f.exists(".omp/profiles/home/agent/"+ompExtension) ||
		f.exists(".pi/agent/extensions") {
		t.Fatal("hep did not set up the ticked rows alone")
	}

	if got := f.allowed(claudeSettingsFile); !slices.Equal(got, brainReadRules) {
		t.Errorf("Claude Code may do %q", got)
	}

	if info, err := os.Stat(f.path(choicesFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the choices: %v, %v", info, err)
	}

	f.tty, f.terminal = nil, false

	_, stderr, code := f.run("", "install", "--yes")
	if code != 0 || !strings.Contains(stderr, "left out, as you chose before: Pi; name one with --harness") ||
		f.exists(".pi/agent/extensions") {
		t.Errorf("--yes = %d, %q", code, stderr)
	}

	// Leaving a row out never uninstalls it, and naming it forgets the choice.
	f.mustRun("", "install", "--yes", "--harness", "pi")

	if f.exists(choicesFile) && strings.Contains(f.read(choicesFile), "pi") {
		t.Errorf("choices after naming Pi: %s", f.read(choicesFile))
	}
}

// TestInstallListStartsAtTheActiveProfile: while no omp profile has hepos, the
// active one alone is ticked, and a tool left out before starts unticked. In the
// numbered prompt the icons are ASCII.
func TestInstallListStartsAtTheActiveProfile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onlyTools("omp", "pi")
	f.withOMPProfiles()
	f.env = config.Source{"OMP_PROFILE": "work"}
	f.terminal = true

	_, stderr, _ := f.run("q\n", "install")
	for _, want := range []string{
		"1. [ ] + omp (new)", "2. [ ] + omp - home (new)", "3. [x] + omp - work (new)", "4. [x] + Pi (new)",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("no %q in:\n%s", want, stderr)
		}
	}

	if _, stderr, code := f.run("4\n\ny\n", "install", "--no-brain"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	_, stderr, _ = f.run("q\n", "install")
	if !strings.Contains(stderr, "[ ] + Pi (new)") || !strings.Contains(stderr, "[x] = omp - work (up to date)") {
		t.Errorf("the next list:\n%s", stderr)
	}
}

// TestInstallPickerCancels: q, no answer at all, and a no change nothing, nor
// what the next list ticks.
func TestInstallPickerCancels(t *testing.T) {
	t.Parallel()

	for answer, want := range map[string]exit.Code{"q\n": exit.Usage, "": exit.Usage, "1\n\nn\n": exit.OK} {
		f := newFixture(t)
		f.terminal = true
		before := f.snapshot()

		_, stderr, code := f.run(answer, "install")
		if code != int(want) || !strings.Contains(stderr, "cancelled; nothing was changed") {
			t.Fatalf("cancel %q = %d, %q", answer, code, stderr)
		}

		assertSame(t, before, f.snapshot(), "a cancelled install")
	}
}

// TestInstallNamedToolAsksOnce: --harness in a terminal shows the tool and asks
// once; there is nothing to ask when nothing would change.
func TestInstallNamedToolAsksOnce(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.terminal = true

	_, stderr, code := f.run("y\n", "install", "--harness", "pi", "--no-brain")
	if code != 0 || strings.Contains(stderr, "Set up hepos") || !strings.Contains(stderr, "+ Pi  new") ||
		strings.Count(stderr, "Continue?") != 1 {
		t.Errorf("install = %d, %q", code, stderr)
	}

	stdout, stderr, code := f.run("", "install", "--harness", "pi", "--no-brain")
	if code != 0 || strings.Contains(stderr, "Continue?") || !strings.Contains(stdout, "already up to date") {
		t.Errorf("again = %d, %q, %q", code, stdout, stderr)
	}
}

// TestInstallLeavesWhatThePersonChanged: such a tool says so and starts
// unticked; ticking it is refused with the reason unless --force.
func TestInstallLeavesWhatThePersonChanged(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onlyTools("omp", "pi")
	f.mustRun("", "install", "--yes")

	extension := ".omp/agent/" + ompExtension
	f.write(extension, "// mine\n")

	f.terminal = true

	_, stderr, code := f.run("1\nq\n", "install")
	if code != int(exit.Usage) || !strings.Contains(stderr, "1. [ ] ^ omp (changed by you)") ||
		!strings.Contains(stderr, "re-run with --force to install anyway") || strings.Contains(stderr, "[x] ^ omp") {
		t.Errorf("the list = %d, %q", code, stderr)
	}

	_, stderr, _ = f.run("1\nq\n", "install", "--force")
	if !strings.Contains(stderr, "1. [ ] ^ omp (changed by you)") ||
		!strings.Contains(stderr, "1. [x] ^ omp (changed by you)") {
		t.Errorf("the list with --force: %q", stderr)
	}

	f.terminal = false

	stdout, stderr, code := f.run("", "install", "--yes")
	if code != int(exit.Conflict) || !strings.Contains(stdout, "x omp") || !strings.Contains(stdout, "= Pi") ||
		f.read(extension) != "// mine\n" {
		t.Errorf("--yes = %d, %q, %q", code, stdout, stderr)
	}

	f.mustRun("", "install", "--yes", "--force")

	if f.read(extension) == "// mine\n" {
		t.Error("--force left the change")
	}
}

// TestInstallBrainRulesNeedAPerson: only a yes in a terminal lets Claude Code
// read Brain without asking; every other run says one line and changes nothing,
// and rules the person decided on are left alone.
func TestInstallBrainRulesNeedAPerson(t *testing.T) {
	t.Parallel()

	const note = "Claude Code asks before it reads Brain"

	f := newFixture(t)
	f.login()

	for _, args := range [][]string{{"--yes"}, {"--json"}, {}, {"--force"}} {
		f.terminal = len(args) > 0 && args[0] == "--yes"

		_, stderr, code := f.run("", append([]string{"install", "--harness", "claude-code"}, args...)...)
		if code != 0 || strings.Count(stderr, note) != 1 ||
			strings.Contains(f.read(claudeSettingsFile), "permissions") {
			t.Errorf("%v = %d, %q", args, code, stderr)
		}
	}

	f.terminal = true

	// Everything else is up to date: the question is about Brain alone.
	_, stderr, code := f.run("n\n", "install", "--harness", "claude-code")
	if code != 0 || !strings.Contains(stderr, "will also read Brain") || strings.Contains(stderr, "Each tool gets") ||
		strings.Contains(f.read(claudeSettingsFile), "permissions") {
		t.Errorf("no = %d, %q", code, stderr)
	}

	if _, stderr, code = f.run("y\n", "install", "--harness", "claude-code"); code != 0 {
		t.Fatalf("yes = %d, %q", code, stderr)
	}

	if got := f.allowed(claudeSettingsFile); !slices.Equal(got, brainReadRules) {
		t.Errorf("allowed %q", got)
	}

	if _, stderr, _ = f.run("", "install", "--harness", "claude-code"); strings.Contains(stderr, "Brain") {
		t.Errorf("once allowed: %q", stderr)
	}

	f = newFixture(t)
	f.login()
	f.write(claudeSettingsFile, `{"permissions":{"deny":["`+strings.Join(brainReadRules[:4], `","`)+`","Bash"]}}`)

	f.terminal = true

	if _, stderr, _ = f.run("y\n", "install", "--harness", "claude-code"); strings.Contains(stderr, "Brain") {
		t.Errorf("rules the person denied: %q", stderr)
	}
}

// TestInstallKeepsEarlierChoices: a run without --auth or --make-default keeps
// what each tool has, next to tools in another mode, and only the flag changes
// it.
func TestInstallKeepsEarlierChoices(t *testing.T) {
	t.Parallel()

	const codexDefault = "model_provider = \"hep-qa-infra\""

	f := newFixture(t)
	f.onlyTools("omp", "pi", "codex", "opencode")
	f.login()
	f.mustRun(testKey, "install", "--auth", "key", "--key-stdin", "--opencode-key-file", "--make-default",
		"--harness", "pi,codex,opencode")

	keyed := f.snapshot()

	report := setupJSON(t, f.mustRun("", "install", "--yes", "--json"))
	if report.Auth != "" || len(report.Harnesses) != 4 {
		t.Fatalf("report = %+v", report)
	}

	for _, h := range report.Harnesses {
		if want := map[bool]string{true: "login", false: "key"}[h.ID == "omp"]; h.Auth != want ||
			h.Changed != (h.ID == "omp") {
			t.Errorf("%s: auth %s, changed %v", h.ID, h.Auth, h.Changed)
		}
	}

	for _, file := range []string{".pi/agent/models.json", ".codex/config.toml", ".config/opencode/opencode.json"} {
		if f.read(file) != keyed[file] {
			t.Errorf("a second run changed %s:\n%s", file, f.read(file))
		}
	}

	f.mustRun("", "install", "--harness", "codex", "--make-default=false")

	if strings.Contains(f.read(".codex/config.toml"), codexDefault) {
		t.Error("--make-default=false left the default")
	}

	f.mustRun("", "install", "--harness", "pi", "--auth", "login")

	if !f.exists(".pi/agent/extensions") {
		t.Error("--auth login left Pi on the key")
	}

	// A new key goes to the tools that use one.
	f.mustRun(testKey2, "install", "--harness", "omp,opencode", "--key-stdin")

	if f.storedKey() != testKey2 || !f.exists(".omp/agent/"+ompExtension) {
		t.Error("--key-stdin alone did not just replace the key")
	}

	if _, stderr, code := f.run(testKey, "install", "--harness", "omp", "--key-stdin"); code != int(exit.Usage) ||
		!strings.Contains(stderr, "add --auth key") {
		t.Errorf("--key-stdin without a tool that uses a key = %d, %q", code, stderr)
	}
}

// TestInstallWithoutItsKey: tools whose stored key is gone fail with the way
// back, and the others go on.
func TestInstallWithoutItsKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onlyTools("omp", "pi")
	f.login()
	f.mustRun(testKey, "install", "--auth", "key", "--key-stdin", "--harness", "pi")
	delete(f.ring.secrets, credentials.Service+"/gateway-qa.hep.dev")

	// Never a prompt for it either.
	for _, terminal := range []bool{false, true} {
		f.terminal = terminal

		stdout, stderr, code := f.run("", "install", "--yes")
		if code != int(exit.Auth) || !strings.Contains(stdout, "x Pi") || !f.exists(".omp/agent/"+ompExtension) ||
			!strings.Contains(stderr, "`hep install --harness pi --key-stdin --env qa < key.txt`") ||
			!strings.Contains(stderr, "`hep install --harness pi --env qa --auth login`") {
			t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
		}
	}

	f.terminal = false
	f.mustRun(testKey2, "install", "--harness", "pi", "--key-stdin")

	if f.storedKey() != testKey2 {
		t.Error("the way back did not store the key")
	}
}

// TestInstallKeepsTheProject: a project install of Claude Code is repaired in
// its project, wherever hep runs, until --scope changes it.
func TestInstallKeepsTheProject(t *testing.T) {
	t.Parallel()

	const settings = "project/.claude/settings.local.json"

	f := newFixture(t)
	f.models = claudeModelList
	f.login()
	f.mustRun("", "install", "--harness", "claude-code", "--scope", "project")

	want := f.read(settings)
	f.models = strings.Replace(claudeModelList, "claude-opus", "claude-opus-new", 1)
	f.cwd = "elsewhere"
	f.write("elsewhere/README", "another checkout\n")
	f.mustRun("", "install", "--harness", "claude-code")

	if f.read(settings) == want || f.exists("elsewhere/.claude") || f.exists(claudeSettingsFile) {
		t.Error("the run did not stay in the project")
	}

	f.mustRun("", "install", "--harness", "claude-code", "--scope", "user")

	if !f.exists(claudeSettingsFile) || f.exists(settings) {
		t.Error("--scope user did not move it")
	}
}

// TestInstallSaysWhatItReplaces: the question names the claude.ai login Claude
// Code stops using, once.
func TestInstallSaysWhatItReplaces(t *testing.T) {
	t.Parallel()

	const notice = "Claude Code will use hepos instead of your claude.ai login, in "

	f := newFixture(t)
	f.login()
	f.terminal = true

	for scope, want := range map[string]string{"user": "every session.", "project": "this project."} {
		_, stderr, _ := f.run("n\n", "install", "--harness", "claude-code", "--scope", scope)
		if !strings.Contains(stderr, notice+want+"\n") {
			t.Errorf("--scope %s: %q", scope, stderr)
		}
	}

	f.mustRun("", "install", "--harness", "claude-code", "--no-plugin", "--yes")

	if _, stderr, _ := f.run("n\n", "install", "--harness", "claude-code"); !strings.Contains(stderr, "Continue?") ||
		strings.Contains(stderr, "claude.ai") {
		t.Errorf("an update: %q", stderr)
	}
}

// TestUninstallDryRunKeepsAUsedMarketplace: it names the marketplace's removal
// only when no other hepos plugin stays, as the uninstall does.
func TestUninstallDryRunKeepsAUsedMarketplace(t *testing.T) {
	t.Parallel()

	const removal = "claude plugin marketplace remove hepos"

	f := newFixture(t)
	f.mustRun("", "install", "--harness", "claude-code")

	dryRun := []string{"uninstall", "--harness", "claude-code", "--dry-run"}
	if out := f.mustRun("", dryRun...); !strings.Contains(out, removal) {
		t.Errorf("alone: %s", out)
	}

	f.actClaudePlugin("plugin install hep@hepos --scope user")

	if out := f.mustRun("", dryRun...); strings.Contains(out, removal) ||
		!strings.Contains(out, "claude plugin uninstall hep-qa@hepos") {
		t.Errorf("with another hepos plugin: %s", out)
	}
}

// TestUninstallTakesWhatHepAdded: the list has only tools with something from
// hep, also one `hep install` refuses that has skills from hepos Registry.
func TestUninstallTakesWhatHepAdded(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withEveryTool()
	f.mustRun("", "install", "--yes", "--harness", "omp,kiro")

	skill := ".hermes/skills/pdf"
	f.write(skill+"/SKILL.md", "a skill\n")
	f.hadSkill("acme/skills", skill, "hermes")

	for harness, want := range map[string]string{"hermes": `"installed":1`, "openclaw": `"installed":0`} {
		if out := f.mustRun("", "doctor", "--harness", harness, "--env", "qa", "--json"); !strings.Contains(out, want) {
			t.Errorf("doctor --harness %s has no %s: %s", harness, want, out)
		}
	}

	f.terminal = true

	_, stderr, _ := f.run("q\n", "uninstall")
	for _, want := range []string{
		"Take hepos QA out of:", "1. [x] omp\n", "2. [x] Kiro\n", "3. [x] Hermes Agent\n",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("no %q in:\n%s", want, stderr)
		}
	}

	if strings.Contains(stderr, "Pi") || strings.Contains(stderr, "Claude Code") {
		t.Errorf("tools without hepos are listed:\n%s", stderr)
	}

	// Kiro alone, after a yes.
	_, stderr, code := f.run("1 3\n\ny\n", "uninstall")
	if code != 0 || strings.Count(stderr, "Continue?") != 1 || f.exists(".kiro/powers") ||
		!f.exists(".omp/agent/"+ompExtension) || !f.exists(skill) {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	f.terminal = false

	report := setupJSON(t, f.mustRun("", "uninstall", "--harness", "hermes", "--json"))
	if len(report.Harnesses) != 1 || !slices.Equal(report.Harnesses[0].Removed, []string{"skills"}) || f.exists(skill) {
		t.Errorf("uninstall --harness hermes = %+v", report)
	}

	if _, stderr, code = f.run("", "uninstall", "--harness", "hermes"); code != int(exit.NotFound) {
		t.Errorf("a tool without anything = %d, %q", code, stderr)
	}

	f.mustRun("", "uninstall", "--yes")

	if f.exists(manifestFile) {
		t.Errorf("records left: %s", f.read(manifestFile))
	}

	if stdout := f.mustRun("", "uninstall", "--yes"); stdout != "Nothing installed for --env qa.\n" {
		t.Errorf("nothing left = %q", stdout)
	}
}

// TestInstallReplacesHeposSkills: with the plugin, hep takes out hepos's own
// skills it installed before, by its receipts; a copy it did not install stays
// and is named.
func TestInstallReplacesHeposSkills(t *testing.T) {
	t.Parallel()

	const ours, theirs = ".claude/skills/hepos-brain", ".claude/skills/hepos-todo"

	f := newFixture(t)
	f.mustRun("", "install", "--no-plugin", "--harness", "claude-code")
	f.write(ours+"/SKILL.md", "from the Registry\n")
	f.write(theirs+"/SKILL.md", "from the person\n")
	f.hadSkill("hepdevorg/skills", ours, "claude-code")

	report := setupJSON(t, f.mustRun("", "install", "--harness", "claude-code", "--dry-run", "--json"))
	if !slices.Contains(report.Harnesses[0].Files, f.path(ours)) {
		t.Errorf("a dry run names %q", report.Harnesses[0].Files)
	}

	_, stderr, code := f.run("", "install", "--harness", "claude-code")
	if code != 0 || f.exists(ours) || !f.exists(theirs) ||
		strings.Count(stderr, "hepos-todo is also in ") != 1 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if stdout := f.mustRun("", "install", "--harness", "claude-code"); !strings.Contains(stdout, "already up to date") {
		t.Errorf("again: %s", stdout)
	}
}

// TestInstallReplacesASharedSkill: a copy two tools read goes once both have
// the plugin, without a word about the other one.
func TestInstallReplacesASharedSkill(t *testing.T) {
	t.Parallel()

	const shared = ".agents/skills/hepos-brain"

	f := newFixture(t)
	f.mustRun("", "install", "--no-plugin", "--harness", "codex,pi")
	f.write(shared+"/SKILL.md", "from the Registry\n")
	f.hadSkill("hepdevorg/skills", shared, "codex", "pi")

	_, stderr, code := f.run("", "install", "--harness", "codex,pi")
	if code != 0 || f.exists(shared) || strings.Contains(stderr, "hepos-brain") {
		t.Fatalf("install = %d, %q", code, stderr)
	}
}

// TestUninstallNamesWhatStays: a skill the person edited stays, and the
// summary says so.
func TestUninstallNamesWhatStays(t *testing.T) {
	t.Parallel()

	const review = ".claude/skills/review"

	f := newFixture(t)
	f.mustRun("", "install", "--harness", "claude-code")
	f.write(review+"/SKILL.md", "from the Registry\n")
	f.hadSkill("acme/skills", review, "claude-code")
	f.write(review+"/SKILL.md", "edited\n")

	stdout, stderr, code := f.run("", "uninstall", "--harness", "claude-code")
	if code == 0 || !f.exists(review) || !strings.Contains(stdout, "removed, but still there: skill review") {
		t.Fatalf("uninstall = %d, %q, %q", code, stdout, stderr)
	}
}

// hadSkill records a skill an earlier `hep` installed at path for targets.
func (f *fixture) hadSkill(source, path string, targets ...string) {
	f.t.Helper()

	hash, err := registry.TreeHash(f.path(path))
	if err != nil {
		f.t.Fatal(err)
	}

	skill := gateway.Package{
		Kind: "skill", Name: filepath.Base(path),
		Source: "https://api.registry.qa.hep.dev/git/github.com/" + source + ".git",
		Commit: strings.Repeat("a", 40), Path: f.path(path), Hash: hash,
	}

	var packages []gateway.Package

	if strings.HasPrefix(path, ".agents/") {
		// The shared copy has a receipt of its own, with the hash.
		shared := skill
		shared.Kind, skill.Hash = gateway.PackageSkillCopy, ""
		packages = append(packages, shared)
	}

	for _, target := range targets {
		skill.Harness = target
		packages = append(packages, skill)
	}

	const config = "skillInstaller:\n  executable: skill-installer\n"

	f.write(".config/agnthub/config.yaml", config)
	f.editManifest(func(manifest *gateway.Manifest) {
		manifest.Installs["registry/qa/agnthub"] = &gateway.Install{
			Product: "registry", Env: "qa", Harness: "agnthub", Auth: "login", SignIn: "hep",
			Files: map[string]*gateway.FileRecord{f.path(".config/agnthub/config.yaml"): {
				Written: sha(config), Pristine: true, Values: []gateway.ValueRecord{},
			}},
			Packages: packages,
		}
	})
}

// TestTokenIsNotForPluginOnlyTools: a tool hep gives no models never gets a
// credential.
func TestTokenIsNotForPluginOnlyTools(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.ring.secrets[credentials.Service+"/gateway-qa.hep.dev"] = testKey

	for _, id := range []string{"kiro", "antigravity", "grok"} {
		for _, auth := range []string{"key", "login"} {
			stdout, stderr, code := f.run(
				"",
				"gateway",
				"token",
				"--harness",
				id,
				"--auth",
				auth,
				"--realm",
				"qa.hep.dev",
			)
			if code != int(exit.Usage) || stdout != "" {
				t.Errorf("token --harness %s --auth %s = %d, %q, %q", id, auth, code, stdout, stderr)
			}
		}
	}
}

// TestEnvReuseReadsTheNewStdin: an Env executed again with another Stdin
// reads that one, not what the last execution buffered.
func TestEnvReuseReadsTheNewStdin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withEveryTool()

	var stderr strings.Builder

	env := &cli.Env{
		Stdin: strings.NewReader("q\n"), Stdout: io.Discard, Stderr: &stderr, Source: f.source(),
		Keyring: f.ring, Terminal: func(any) bool { return true }, AccountHome: f.home,
	}

	if code := cli.Execute(context.Background(), env, []string{"install"}); code != int(exit.Usage) {
		t.Fatalf("first install = %d", code)
	}

	stderr.Reset()

	env.Stdin = strings.NewReader("1\nq\n")

	if code := cli.Execute(context.Background(), env, []string{"install"}); code != int(exit.Usage) ||
		!strings.Contains(stderr.String(), "1. [ ] + Antigravity") {
		t.Fatalf("second install = %d, %q", code, stderr.String())
	}
}

// TestGatewayHasNoInstallCommands: hep install, uninstall and status are the
// only way to install, remove and show hepos Gateway.
func TestGatewayHasNoInstallCommands(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()

	for _, sub := range []string{"install", "uninstall", "status"} {
		_, stderr, code := f.run(testKey, "gateway", sub, "--yes", "--harness", "pi")
		if code != int(exit.Usage) {
			t.Fatalf("hep gateway %s = %d, %q", sub, code, stderr)
		}
	}

	assertSame(t, before, f.snapshot(), "removed gateway subcommands")
}

// TestOldManifestWarnsOnce: a manifest of an earlier version that held
// installs is set aside with one warning per command, however many times
// the command reads it.
func TestOldManifestWarnsOnce(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".config/hep/gateway/install.json", `{"version":2,"installs":{"gateway/qa/omp":{"product":"gateway",`+
		`"harness":"omp","env":"qa","files":{}}}}`)

	_, stderr, code := f.run("", "status")
	if code != 0 || strings.Count(stderr, "hep: warning:") != 1 ||
		!strings.Contains(stderr, "earlier installs are no longer managed by hep") {
		t.Fatalf("status = %d, %q", code, stderr)
	}

	f.write(".config/hep/gateway/install.json", `{"version":2,"installs":{}}`)

	if _, stderr, code = f.run("", "status"); code != 0 || strings.Contains(stderr, "warning") {
		t.Fatalf("status over an empty old manifest = %d, %q", code, stderr)
	}
}

// TestStatusJSONIsOneDocument: hep status --json is one document keyed by
// product.
func TestStatusJSONIsOneDocument(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	if _, stderr, code := f.run(testKey, "install", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "omp"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	stdout, stderr, code := f.run("", "status", "--json")
	if code != 0 {
		t.Fatalf("status = %d, %q", code, stderr)
	}

	var report map[string]struct {
		Installs []struct {
			Harness string `json:"harness"`
		} `json:"installs"`
	}

	if err := sonic.ConfigStd.UnmarshalFromString(stdout, &report); err != nil {
		t.Fatalf("status --json is not one document: %v\n%s", err, stdout)
	}

	if len(report["gateway"].Installs) != 1 || report["gateway"].Installs[0].Harness != "omp" {
		t.Fatalf("status --json = %s", stdout)
	}

	text, _, code := f.run("", "status")
	if code != 0 || !strings.Contains(text, "omp") {
		t.Fatalf("status = %d, %q", code, text)
	}
}

// TestInstallSignInList: the tools left to sign in to read as a list, however many
// omp profiles there are, and the commands stand in one column.
func TestInstallSignInList(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".omp/profiles/work/agent/config.yml", "")

	install := []string{"install", "--yes", "--harness", "omp,pi,opencode", "--omp-profile", "all"}

	const want = "ign in once inside:\n  omp, omp - work and Pi  /login\n  OpenCode                /connect\n"

	for _, run := range []string{"first", "second"} {
		if stdout := f.mustRun("", install...); !strings.Contains(stdout, want) {
			t.Errorf("%s install:\n%s\nwant %s", run, stdout, want)
		}
	}
}
