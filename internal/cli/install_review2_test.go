package cli_test

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// TestUninstallNamesThePersonsPlugin: a plugin hep did not install stays, and
// each tool's row and report say how to remove it.
func TestUninstallNamesThePersonsPlugin(t *testing.T) {
	t.Parallel()

	const ids = "omp,claude-code,antigravity,kiro"

	commands := map[string]string{
		"omp":         "omp plugin uninstall " + qaPlugin,
		"claude-code": "claude plugin uninstall " + qaPlugin + " --scope user",
		"antigravity": "agy plugin uninstall hep-qa",
		"kiro":        "kiro-cli powers uninstall hep-qa",
	}

	f := newFixture(t)
	f.withEveryTool()
	// A plugin without a record of hep's is the person's.
	f.mustRun("", "install", "--harness", ids)
	f.editManifest(func(manifest *gateway.Manifest) {
		maps.DeleteFunc(manifest.Installs, func(_ string, install *gateway.Install) bool {
			return install.Product == gateway.ProductPlugin
		})
	})

	dryRun := f.mustRun("", "uninstall", "--yes", "--dry-run")
	report := setupJSON(t, f.mustRun("", "uninstall", "--yes", "--json"))
	text := f.mustRun("", "uninstall", "--harness", ids)

	if len(report.Harnesses) != len(commands) || strings.Contains(text, "removed") || strings.Contains(text, "= ") {
		t.Errorf("uninstall = %+v\n%s", report, text)
	}

	for _, h := range report.Harnesses {
		command := commands[h.ID]
		if h.Plugin == nil || !h.Plugin.Installed || !slices.Equal(h.Plugin.RemoveWith, []string{command}) ||
			slices.Contains(h.Removed, "plugin") {
			t.Errorf("%s: %+v", h.ID, h)
		}

		for what, out := range map[string]string{"dry run": dryRun, "summary": text} {
			if !strings.Contains(out, "the hepos plugin stays, as you installed it; to remove it, run `"+command+"`") {
				t.Errorf("the %s does not name %q:\n%s", what, command, out)
			}
		}
	}

	if !f.exists(".kiro/powers/installed.json") {
		t.Error("hep removed the person's plugin")
	}
}

// TestInstallYesMovesAFormerCopy: Antigravity's and Kiro's plugin from the
// former repository moves with --yes and starts ticked; one from another
// repository is the person's and stays.
func TestInstallYesMovesAFormerCopy(t *testing.T) {
	t.Parallel()

	files := map[string]string{
		"Antigravity": ".gemini/config/plugins/hep-qa/plugin.json", "Kiro": ".kiro/powers/installed/hep-qa/plugin.json",
	}

	f := newFixture(t)
	f.withEveryTool()
	f.onlyTools()
	f.mustRun("", "install", "--harness", "antigravity,kiro")

	from := func(repo string) {
		for _, file := range files {
			f.write(file, strings.Replace(fakeManifest, pluginRepo, repo, 1))
		}
	}

	from(formerRepo)

	f.terminal = true

	if _, stderr, _ := f.run("q\n", "install"); !strings.Contains(stderr, "[x] ^ Antigravity") ||
		!strings.Contains(stderr, "[x] ^ Kiro") {
		t.Errorf("the list: %q", stderr)
	}

	f.terminal = false
	f.mustRun("", "install", "--yes")

	for tool, file := range files {
		if f.read(file) != fakeManifest {
			t.Errorf("%s was not moved: %s", tool, f.read(file))
		}
	}

	from("someone/hep-plugins")
	f.mustRun("", "install", "--yes")

	for tool, file := range files {
		if !strings.Contains(f.read(file), "someone/") {
			t.Errorf("%s lost the person's plugin", tool)
		}
	}
}

// TestInstallYesLeavesClaudeCodesOtherEnvironment: Claude Code takes one
// environment, so --yes goes on without it; naming it is refused in one line
// that says how to switch.
func TestInstallYesLeavesClaudeCodesOtherEnvironment(t *testing.T) {
	t.Parallel()

	const how = "it is set up for --env prod and takes one environment at a time; to switch, run `hep uninstall " +
		"--harness claude-code --env prod`, then `hep install --harness claude-code --env qa`\n"

	f := newFixture(t)
	f.onlyTools("claude", "pi")
	f.mustRun("", "install", "--harness", "claude-code", "--env", "prod")

	before := f.read(claudeSettingsFile)

	stdout, stderr, code := f.run("", "install", "--yes")
	if code != 0 || !strings.Contains(stdout, "Pi") || strings.Contains(stdout, "Claude Code") ||
		!strings.Contains(stderr, "hep: Claude Code skipped: "+how) {
		t.Errorf("--yes = %d, %q, %q", code, stdout, stderr)
	}

	_, stderr, code = f.run("", "install", "--harness", "claude-code", "--force")
	if code != int(exit.Conflict) || !strings.HasSuffix(stderr, "Claude Code: "+how) ||
		strings.Contains(stderr, "ANTHROPIC") {
		t.Errorf("--harness claude-code = %d, %q", code, stderr)
	}

	if f.read(claudeSettingsFile) != before {
		t.Error("prod's settings changed")
	}

	if err := os.Remove(f.path("bin/pi")); err != nil {
		t.Fatal(err)
	}

	if _, stderr, code = f.run("", "install", "--yes"); code != 0 {
		t.Errorf("--yes with nothing else = %d, %q", code, stderr)
	}
}

// TestInstallIsQuietAboutBackups: a file that hep's earlier server leaves
// different from its backup is no news in an install; --json names the backup.
func TestInstallIsQuietAboutBackups(t *testing.T) {
	t.Parallel()

	const config = ".omp/agent/mcp.json"

	for _, format := range []string{"--json=false", "--json"} {
		f := newFixture(t)
		f.write(config, "{\n  \"mcpServers\": {\"mine\": {\"command\": \"x\"}}\n}\n")
		f.hadHepm("login", "omp")
		f.write(config, strings.Replace(f.read(config), `"x"`, `"y"`, 1))

		stdout, stderr, code := f.run("", "install", "--harness", "omp", format)
		if code != 0 || strings.Contains(f.read(config), "hepm-qa") || strings.Contains(stderr, "backup") ||
			format == "--json" && !strings.Contains(stdout, `"backup"`) {
			t.Errorf("install %s = %d, %q, %q", format, code, stdout, stderr)
		}
	}
}

// TestInstallDryRunNamesACopyOnce: several tools read one copy of a skill.
func TestInstallDryRunNamesACopyOnce(t *testing.T) {
	t.Parallel()

	const shared = ".agents/skills/hepos-brain"

	f := newFixture(t)
	f.mustRun("", "install", "--no-plugin", "--harness", "codex,pi")
	f.write(shared+"/SKILL.md", "from the Registry\n")
	f.hadSkill("hepdevorg/skills", shared, "codex", "pi")

	out := f.mustRun("", "install", "--harness", "codex,pi", "--dry-run")
	if strings.Count(out, "would remove: "+f.path(shared)+"\n") != 1 {
		t.Errorf("dry run:\n%s", out)
	}
}

// TestInstallIconsMatchTheirWords: each icon of the summary has one word, also
// when hep's records are gone and when a run has nothing it may change.
func TestInstallIconsMatchTheirWords(t *testing.T) {
	t.Parallel()

	const (
		skill = ".claude/skills/hepos-brain"
		known = ".claude/plugins/known_marketplaces.json"
	)

	words := map[string]string{"+": "installed", "^": "updated", "=": "already up to date"}
	seen := map[string]bool{}

	f := newFixture(t)
	f.onlyTools("claude", "omp")

	check := func(args ...string) {
		t.Helper()

		for line := range strings.Lines(f.mustRun("", append([]string{"install"}, args...)...)) {
			icon, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
			if word, ok := words[icon]; ok {
				seen[icon] = true

				if !strings.HasSuffix(rest, "  "+word) {
					t.Errorf("%v: %q", args, line)
				}
			}
		}
	}

	check("--harness", "omp")
	check("--yes")

	// Claude Code still has the plugin, but not where it came from.
	f.remove(known)
	check("--yes")
	f.remove(manifestFile)
	f.remove(known)
	check("--yes", "--force")

	// An edited server of an earlier hep stays: something to do, nothing done.
	f.hadHepm("login", "omp")
	f.write(".omp/agent/mcp.json", strings.Replace(f.read(".omp/agent/mcp.json"), `"serve"`, `"serve","-v"`, 1))
	check("--yes")

	f.write(skill+"/SKILL.md", "from the Registry\n")
	f.hadSkill("hepdevorg/skills", skill, "claude-code")
	check("--yes")

	if len(seen) != len(words) {
		t.Errorf("saw only %v", seen)
	}
}
