package cli_test

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// failsOn makes the tools' commands that contain part fail, once they have done
// their work or without it.
func (f *fixture) failsOn(part string, done bool) {
	f.onHarness = func(name string, args []string) error {
		if !strings.Contains(strings.Join(args, " "), part) {
			return nil
		}

		if done {
			f.actPlugin(name, args)
		}

		return errors.New("timed out")
	}
}

// TestInstallRecordsAPluginWhoseCommandFailed: a command that installs the
// plugin and then fails still leaves hep's plugin, which uninstall removes.
func TestInstallRecordsAPluginWhoseCommandFailed(t *testing.T) {
	t.Parallel()

	for harness, commands := range map[string][2]string{
		"pi":          {"install git:", "remove git:"},
		"claude-code": {"plugin install", "plugin uninstall " + qaPlugin},
	} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.failsOn(commands[0], true)

			stdout, _, code := f.run("", "install", "--harness", harness, "--json")
			if report := setupJSON(t, stdout); code != int(exit.Failure) || !report.Harnesses[0].Plugin.Installed ||
				!report.Harnesses[0].Plugin.Changed || report.Harnesses[0].Error == "" {
				t.Fatalf("install = %d, %s", code, stdout)
			}

			f.onHarness = nil
			f.mustRun("", "install", "--harness", harness)

			report := setupJSON(t, f.mustRun("", "uninstall", "--harness", harness, "--json"))
			if !slices.Contains(report.Harnesses[0].Removed, "plugin") || !f.ranMatching(commands[1]) {
				t.Errorf("uninstall = %+v; ran %q", report, *f.ran)
			}
		})
	}
}

// TestUninstallPluginFailureCanBeRetried: a plugin that stays is an error beside
// what did go, and the same command removes it later.
func TestUninstallPluginFailureCanBeRetried(t *testing.T) {
	t.Parallel()

	for harness, removal := range map[string]string{
		"pi": "remove git:", "claude-code": "plugin uninstall", "codex": "plugin remove",
	} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.mustRun("", "install", "--harness", harness)
			f.failsOn(removal, false)

			uninstall := []string{"uninstall", "--harness", harness}

			stdout, _, code := f.run("", append(uninstall, "--json")...)
			if h := setupJSON(t, stdout).Harnesses[0]; code != int(exit.Failure) || !h.Changed ||
				!slices.Equal(h.Removed, []string{"models"}) || !strings.Contains(h.Error, "timed out") {
				t.Fatalf("a failed uninstall = %d, %s", code, stdout)
			}

			if stdout, _, code = f.run("", uninstall...); code != int(exit.Failure) ||
				!strings.Contains(stdout, "timed out") {
				t.Errorf("a second failure = %d, %q", code, stdout)
			}

			f.onHarness = nil
			f.mustRun("", uninstall...)

			if _, _, code = f.run("", uninstall...); code != int(exit.NotFound) {
				t.Errorf("once it is gone = %d", code)
			}
		})
	}

	// Gone although the command failed is gone.
	f := newFixture(t)
	f.mustRun("", "install", "--harness", "claude-code")
	f.failsOn("plugin uninstall", true)
	f.mustRun("", "uninstall", "--harness", "claude-code")
}

// TestUninstallKeepsThePersonsPlugin: a plugin the person replaced with a fork
// stays, and hep says so.
func TestUninstallKeepsThePersonsPlugin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "install", "--harness", "claude-code,codex")
	f.editJSON(".claude/plugins/known_marketplaces.json", githubSource("someone/hep-plugins"), "hepos")
	f.write(".codex/config.toml", strings.Replace(f.read(".codex/config.toml"), pluginRepo, "someone/hep-plugins", 1))

	*f.ran = nil

	stdout, stderr, code := f.run("", "uninstall", "--yes", "--json")
	if code != 0 || strings.Count(stderr, "it is from a source of your own") != 2 ||
		f.ranMatching("plugin uninstall") ||
		f.ranMatching("plugin remove") ||
		f.ranMatching("marketplace remove") {
		t.Fatalf("uninstall = %d, %q; ran %q", code, stderr, *f.ran)
	}

	for _, h := range setupJSON(t, stdout).Harnesses {
		if slices.Contains(h.Removed, "plugin") {
			t.Errorf("%s: removed %q", h.ID, h.Removed)
		}
	}
}

// TestInstallLeavesAnEditedHeposSkill: a hepos skill the person changed stays,
// and does not leave the tool on "update" for good.
func TestInstallLeavesAnEditedHeposSkill(t *testing.T) {
	t.Parallel()

	const skill = ".claude/skills/hepos-brain"

	f := newFixture(t)
	f.mustRun("", "install", "--no-plugin", "--harness", "claude-code")
	f.write(skill+"/SKILL.md", "from the Registry\n")
	f.hadSkill("hepdevorg/skills", skill, "claude-code")
	f.write(skill+"/SKILL.md", "mine\n")
	f.mustRun("", "install", "--harness", "claude-code")

	h := setupJSON(t, f.mustRun("", "install", "--harness", "claude-code", "--dry-run", "--json")).Harnesses[0]
	if h.State != "up_to_date" || h.Changed || len(h.Files) != 0 || !f.exists(skill) {
		t.Errorf("again: %+v", h)
	}
}

// TestInstallNamesASecondHepm: a hepos MCP Gateway hep did not add is named, one
// line each, and stays; another environment's is no second one.
func TestInstallNamesASecondHepm(t *testing.T) {
	t.Parallel()

	const (
		address = `"https://gw.mcp.qa.hep.dev/"`
		serve   = `{"command":"/usr/local/bin/hep","args":["mcp","serve","--env","qa","--server","hepm"]}`
		prod    = `"prod":{"command":"hep","args":["mcp","serve","--server","hepm"]}`
	)

	f := newFixture(t)
	f.withEveryTool()
	f.withOMPProfiles()

	files := map[string]string{
		".codex/config.toml":                    "[mcp_servers.mine]\nurl = " + address + "\n",
		".kiro/settings/mcp.json":               `{"mcpServers":{"mine":{"url":` + address + `}}}`,
		".gemini/config/mcp_config.json":        `{"mcpServers":{"mine":{"serverUrl":` + address + `}}}`,
		".claude.json":                          `{"mcpServers":{"mine":` + serve + `,` + prod + `}}`,
		".omp/agent/mcp.json":                   `{"mcpServers":{"mine":` + serve + `}}`,
		".omp/profiles/work/agent/mcp.json":     `{"mcpServers":{"mine":` + serve + `,"other":{"command":"x"}}}`,
		".config/opencode/unrelated-notes.json": `{}`,
	}
	for rel, body := range files {
		f.write(rel, body)
	}

	for range 2 {
		_, stderr, code := f.run("", "install", "--yes", "--omp-profile", "all")
		if code != 0 || strings.Count(stderr, "hepos MCP Gateway is also in ") != 6 {
			t.Fatalf("install = %d, %q", code, stderr)
		}

		for rel := range files {
			line := "hep: hepos MCP Gateway is also in ~/" + rel + " as mine, not from hep; remove one of them\n"
			if !strings.Contains(rel, "unrelated") && !strings.Contains(stderr, line) {
				t.Errorf("no %q in %q", line, stderr)
			}
		}
	}

	if !strings.Contains(f.read(".claude.json"), `"mine"`) {
		t.Error("hep took out what it did not add")
	}
}

// TestInstallNewKeyNamesOpenCodesFlags: the way on for OpenCode's key file is a
// command that works.
func TestInstallNewKeyNamesOpenCodesFlags(t *testing.T) {
	t.Parallel()

	const flags = "--auth key --opencode-key-file"

	f := newFixture(t)
	f.mustRun(
		testKey,
		append([]string{"install", "--harness", "omp,opencode", "--key-stdin"}, strings.Fields(flags)...)...)

	newKey := []string{"install", "--harness", "omp", "--key-stdin"}

	_, stderr, code := f.run(testKey2, newKey...)
	if code != int(exit.Usage) || !strings.Contains(stderr, "re-run with "+flags) {
		t.Fatalf("a new key = %d, %q", code, stderr)
	}

	f.mustRun(testKey2, append(newKey, strings.Fields(flags)...)...)
}

// TestUninstallDropsAnEqualBackup: a file two environments changed comes back as
// it was, whichever goes first, so hep neither says otherwise nor keeps a copy.
func TestUninstallDropsAnEqualBackup(t *testing.T) {
	t.Parallel()

	const (
		config   = ".codex/config.toml"
		original = "sandbox_mode = \"read-only\"\n"
	)

	f := newFixture(t)
	f.write(config, original)

	said := ""

	for _, verb := range []string{"install", "uninstall"} {
		for _, env := range []string{"qa", "prod"} {
			_, stderr, code := f.run("", verb, "--harness", "codex", "--env", env)
			if code != 0 {
				t.Fatalf("%s --env %s = %d, %q", verb, env, code, stderr)
			}

			said = stderr
		}
	}

	if f.read(config) != original {
		t.Fatalf("uninstall left:\n%s", f.read(config))
	}

	left, err := os.ReadDir(f.path(backupsDir))
	if err != nil && !os.IsNotExist(err) || len(left) != 0 || strings.Contains(said, "byte for byte") {
		t.Errorf("backups %v (%v), %q", left, err, said)
	}
}

// TestInstallYesKeepsTheOtherPiPlugin: Pi holds one hepos plugin, so --yes does
// not swap another environment's; naming Pi does, and says so.
func TestInstallYesKeepsTheOtherPiPlugin(t *testing.T) {
	t.Parallel()

	const settings = `{"packages":["git:github.com/` + pluginRepo + `"]}`

	f := newFixture(t)
	f.onlyTools("omp", "pi")
	f.write(".pi/agent/settings.json", settings)

	stdout, stderr, code := f.run("", "install", "--yes")
	if code != 0 || strings.Contains(stdout, "Pi") || f.read(".pi/agent/settings.json") != settings ||
		!strings.Contains(stderr, "hep: Pi skipped: hep would replace its hepos plugin for prod; to do that, "+
			"run `hep install --harness pi --env qa`\n") {
		t.Fatalf("--yes = %d, %q, %q", code, stdout, stderr)
	}

	f.terminal = true

	if _, stderr, _ = f.run("q\n", "install"); !strings.Contains(stderr, "[ ] ^ Pi") &&
		!strings.Contains(stderr, "[ ] + Pi") {
		t.Errorf("the list: %q", stderr)
	}

	f.terminal = false

	if _, stderr, code = f.run("", "install", "--harness", "pi"); code != 0 ||
		!strings.Contains(stderr, "hep: Pi: replaces its hepos plugin for prod\n") ||
		!strings.Contains(f.read(".pi/agent/settings.json"), "@pi-qa") {
		t.Errorf("--harness pi = %d, %q", code, stderr)
	}
}

// TestToolOutputIsMadeSafe: what a tool prints or records cannot write the
// clipboard, colour the terminal or turn the text around.
func TestToolOutputIsMadeSafe(t *testing.T) {
	t.Parallel()

	const nasty = "\x1b]52;c;aGVwb3M=\x07\x1b[31m\u202e"

	safe := func(what, text string) {
		t.Helper()

		if strings.ContainsAny(text, "\x1b\x07\u202e") || strings.Contains(text, "aGVwb3M") {
			t.Errorf("%s: %q", what, text)
		}
	}

	f := newFixture(t)
	f.onHarness = func(string, []string) error { return errors.New(nasty + "\n" + nasty + "no network") }

	for _, harness := range []string{"pi", "claude-code"} {
		stdout, stderr, code := f.run("", "install", "--harness", harness)
		if code != int(exit.Failure) || !strings.Contains(stdout, "no network") ||
			!strings.Contains(stderr, "no network") {
			t.Errorf("%s = %d, %q, %q", harness, code, stdout, stderr)
		}

		safe(harness, stdout+stderr)
	}

	f.onHarness = nil
	f.mustRun("", "install", "--harness", "claude-code")
	f.editJSON(".claude/plugins/installed_plugins.json",
		[]any{map[string]any{"scope": "user", "version": "1.2" + nasty}}, "plugins", qaPlugin)

	status := f.mustRun("", "status")
	if !strings.Contains(status, "1.2") {
		t.Errorf("status = %q", status)
	}

	safe("status", status)
}

// TestInstallRemembersBrainAsks: after `hep brain reads ask`, hep install does
// not offer the rules again until `allow`.
func TestInstallRemembersBrainAsks(t *testing.T) {
	t.Parallel()

	const offer = "will also read Brain"

	f := newFixture(t)
	f.login()

	reads := func(verb string) {
		f.terminal = false
		f.mustRun("", "brain", "reads", verb, "--harness", "claude-code", "--env", "qa", "--yes")
	}

	offers := func() bool {
		f.terminal = true
		_, stderr, _ := f.run("n\n", "install", "--harness", "claude-code")

		return strings.Contains(stderr, offer)
	}

	if !offers() {
		t.Fatal("the first install does not offer the rules")
	}

	reads("allow")
	reads("ask")

	if offers() {
		t.Error("offered again after ask")
	}

	if status := f.mustRun("", "status"); !strings.Contains(status, "as you chose") {
		t.Errorf("status = %q", status)
	}

	reads("allow")
	f.mustRun("", "uninstall", "--harness", "claude-code", "--yes")

	if !offers() {
		t.Error("allow did not forget ask")
	}
}

// TestInstallDryRunNamesCopilotsMove: hep itself changes the marketplace's
// address, so a dry run names that file too.
func TestInstallDryRunNamesCopilotsMove(t *testing.T) {
	t.Parallel()

	const settings = ".copilot/settings.json"

	f := newFixture(t)
	f.mustRun("", "install", "--harness", "copilot")
	f.write(settings, strings.Replace(f.read(settings), pluginRepo, formerRepo, 1))

	before := f.snapshot()

	h := setupJSON(t, f.mustRun("", "install", "--harness", "copilot", "--dry-run", "--json")).Harnesses[0]
	if !slices.Contains(h.Files, f.path(settings)) {
		t.Errorf("files = %q", h.Files)
	}

	if out := f.mustRun(
		"",
		"install",
		"--harness",
		"copilot",
		"--dry-run",
	); !strings.Contains(
		out,
		"+++ "+f.path(settings),
	) {
		t.Errorf("no diff of %s in:\n%s", settings, out)
	}

	assertSame(t, before, f.snapshot(), "a dry run")
}
