package cli_test

import (
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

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
	if code != 0 || f.ranMatching("plugin uninstall") ||
		f.ranMatching("plugin remove") ||
		f.ranMatching("marketplace remove") {
		t.Fatalf("uninstall = %d, %q; ran %q", code, stderr, *f.ran)
	}

	for _, h := range setupJSON(t, stdout).Harnesses {
		if slices.Contains(h.Removed, "plugin") || h.Plugin == nil || !h.Plugin.Installed ||
			len(h.Plugin.RemoveWith) != 0 {
			t.Errorf("%s: %+v", h.ID, h)
		}
	}

	if out := f.mustRun("", "uninstall", "--yes"); strings.Count(out, "it is from a source of your own") != 2 {
		t.Errorf("again: %s", out)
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
		".codex/config.toml":                "[mcp_servers.mine]\nurl = " + address + "\n",
		".kiro/settings/mcp.json":           `{"mcpServers":{"mine":{"url":` + address + `}}}`,
		".gemini/config/mcp_config.json":    `{"mcpServers":{"mine":{"serverUrl":` + address + `}}}`,
		".claude.json":                      `{"mcpServers":{"mine":` + serve + `,` + prod + `}}`,
		".omp/agent/mcp.json":               `{"mcpServers":{"mine":` + serve + `}}`,
		".omp/profiles/work/agent/mcp.json": `{"mcpServers":{"mine":` + serve + `,"other":{"command":"x"}}}`,
		".config/opencode/opencode.json": `{"mcp":{"mine":{"type":"local","command":["hep","mcp","serve","--env","qa"]},` +
			`"prod":{"type":"local","command":["hep","mcp","serve"]}}}`,
		".pi/agent/mcp.json":        `{"mcpServers":{"mine":` + serve + `}}`,
		".copilot/mcp-config.json":  `{"mcpServers":{"mine":{"type":"http","url":` + address + `}}}`,
		".config/opencode/notes.md": "",
	}
	for rel, body := range files {
		f.write(rel, body)
	}

	for range 2 {
		_, stderr, code := f.run("", "install", "--yes", "--omp-profile", "all")
		if code != 0 || strings.Count(stderr, "hepos MCP Gateway is also in ") != 9 {
			t.Fatalf("install = %d, %q", code, stderr)
		}

		for rel := range files {
			line := "hep: hepos MCP Gateway is also in ~/" + rel + " as mine, not from hep; remove one of them\n"
			if !strings.Contains(rel, "notes") && !strings.Contains(stderr, line) {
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

// TestInstallYesKeepsTheOtherPiPlugin: Pi holds one hepos plugin, so --yes sets
// up its models and leaves another environment's plugin; naming Pi swaps it, and
// says so. The list has it unticked, which is no choice of the person's.
func TestInstallYesKeepsTheOtherPiPlugin(t *testing.T) {
	t.Parallel()

	const settings = `{"packages":["git:github.com/` + pluginRepo + `"]}`

	f := newFixture(t)
	f.onlyTools("pi")
	f.write(".pi/agent/settings.json", settings)

	for _, want := range []string{"+ Pi", "= Pi"} {
		stdout, stderr, code := f.run("", "install", "--yes")
		if code != 0 || !strings.Contains(stdout, want) || f.read(".pi/agent/settings.json") != settings ||
			!f.exists(".pi/agent/extensions") ||
			!strings.Contains(stderr, "hep: Pi: plugin skipped: hep would replace its hepos plugin for prod; to do "+
				"that, run `hep install --harness pi --env qa`\n") {
			t.Fatalf("--yes = %d, %q, %q", code, stdout, stderr)
		}
	}

	writeExecutable(t, f.path("bin/omp"))

	f.terminal = true

	_, stderr, code := f.run("\ny\n", "install", "--no-brain")
	if code != 0 || !strings.Contains(stderr, "[ ] ^ Pi") || f.exists(choicesFile) {
		t.Errorf("the list = %d, %q; choices kept: %v", code, stderr, f.exists(choicesFile))
	}

	f.terminal = false

	if _, stderr, code = f.run("", "install", "--harness", "pi"); code != 0 ||
		!strings.Contains(stderr, "hep: Pi: replaces its hepos plugin for prod\n") ||
		!strings.Contains(f.read(".pi/agent/settings.json"), "@pi-qa") {
		t.Errorf("--harness pi = %d, %q", code, stderr)
	}
}

// TestPluginFailureSaysWhy: a tool prints its progress first, so the reason is
// its last line, or hep's limit.
func TestPluginFailureSaysWhy(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onHarness = func(string, []string) error {
		return errors.New("Cloning the plugin…\nResolving\nfatal: no network")
	}

	for _, harness := range []string{"pi", "claude-code"} {
		if stdout, _, code := f.run("", "install", "--harness", harness); code != int(exit.Failure) ||
			!strings.Contains(stdout, "fatal: no network") || strings.Contains(stdout, "Cloning") {
			t.Errorf("%s = %d, %q", harness, code, stdout)
		}
	}

	f.pluginLimit = time.Millisecond
	f.onHarness = func(string, []string) error {
		<-time.After(20 * time.Millisecond)

		return errors.New("Cloning the plugin…")
	}

	if stdout, _, _ := f.run("", "install", "--harness", "pi"); !strings.Contains(stdout, "took longer than ") ||
		strings.Contains(stdout, "Cloning") {
		t.Errorf("at the limit: %q", stdout)
	}
}

// TestUninstallAfterARefresh: hep changed the models after it added the Brain
// rules, and the file still comes back as it was: no warning, no backup.
func TestUninstallAfterARefresh(t *testing.T) {
	t.Parallel()

	const settings = "{\n  \"theme\": \"dark\",\n  \"permissions\": {\n    \"allow\": [\n      \"WebSearch\"\n    ]\n  }\n}\n"

	f := newFixture(t)
	f.models = claudeModelList
	f.login()
	f.write(claudeSettingsFile, settings)
	f.mustRun("", "install", "--harness", "claude-code")
	f.mustRun("", "brain", "reads", "allow", "--harness", "claude-code", "--env", "qa", "--yes")

	f.models = strings.Replace(claudeModelList, "claude-opus", "claude-opus-new", 1)
	f.mustRun("", "gateway", "refresh", "--harness", "claude-code")

	_, stderr, code := f.run("", "uninstall", "--harness", "claude-code")
	if code != 0 || f.read(claudeSettingsFile) != settings {
		t.Fatalf("uninstall = %d, %q left:\n%s", code, stderr, f.read(claudeSettingsFile))
	}

	left, err := os.ReadDir(f.path(backupsDir))
	if err != nil && !os.IsNotExist(err) || len(left) != 0 || strings.Contains(stderr, "byte for byte") {
		t.Errorf("backups %v (%v), %q", left, err, stderr)
	}
}

// TestStatusHintsNameTheEnvironment: a command copied from QA's status runs
// against QA.
func TestStatusHintsNameTheEnvironment(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()
	f.mustRun("", "install", "--harness", "pi,codex,copilot,claude-code", "--no-plugin")
	f.mustRun("", "install", "--harness", "codex")
	f.write(".codex/config.toml", strings.Replace(f.read(".codex/config.toml"), pluginRepo, formerRepo, 1))

	for _, flag := range []string{"--qa", "--env=qa"} {
		status := f.mustRun("", "status", flag)
		if !strings.Contains(status, "not installed; run") || !strings.Contains(status, "former repository; run") {
			t.Fatalf("status %s misses a state:\n%s", flag, status)
		}

		for _, command := range regexp.MustCompile("`hep [^`]+`").FindAllString(status, -1) {
			if !strings.Contains(command, "--env qa") && !strings.Contains(command, "--qa") {
				t.Errorf("status %s says %s", flag, command)
			}
		}
	}
}

// TestInstallListHasNoTabs: some terminals copy the tabs of a list as tabs, so
// its columns are made of spaces.
func TestInstallListHasNoTabs(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	// The longest name puts the states at a tab stop, where the renderer would
	// move with a tab.
	f.write(".omp/profiles/projects/agent/config.yml", "")

	term := f.openTTY()
	f.env["LANG"] = "C.UTF-8"

	done := term.start(f, "install", "--no-brain")
	term.expect("Set up hepos QA in:")
	term.expect("omp · projects")
	term.expect("↑/↓ move · space choose · enter continue")
	term.keys("j" + "j" + "q")

	if code := term.exit(done); code != int(exit.Usage) {
		t.Fatalf("install = %d", code)
	}

	if strings.Contains(term.seen, "\t") || strings.Contains(term.seen, "\x1b[I") {
		t.Errorf("tabs in %q", term.seen)
	}
}

// TestUninstallTakesTheMarketplaceAlong: hep's marketplace goes with the last of
// its plugins, also when that failed the first time or only the marketplace got
// there.
func TestUninstallTakesTheMarketplaceAlong(t *testing.T) {
	t.Parallel()

	const removal = "marketplace remove hepos"

	for _, harness := range []string{"omp", "codex", "copilot"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			uninstall := []string{"uninstall", "--harness", harness}

			f.mustRun("", "install", "--harness", harness)
			f.mustRun("", "install", "--harness", harness, "--env", "prod")
			f.mustRun("", uninstall...)

			if f.ranMatching(removal) {
				t.Fatalf("removed under prod's plugin: %q", *f.ran)
			}

			f.failsOn("marketplace remove", false)

			prod := append(slices.Clone(uninstall), "--env", "prod")
			if _, _, code := f.run("", prod...); code != int(exit.Failure) {
				t.Fatalf("a failed removal = %d", code)
			}

			f.onHarness, *f.ran = nil, nil
			f.mustRun("", prod...)

			if !f.ranMatching(removal) {
				t.Errorf("the retry ran %q", *f.ran)
			}

			// The marketplace is there by then.
			f.failsOn(map[string]string{
				"omp": "plugin install", "codex": "plugin add", "copilot": "plugin install",
			}[harness], false)

			if _, _, code := f.run("", "install", "--harness", harness); code != int(exit.Failure) {
				t.Fatalf("a failed install = %d", code)
			}

			f.onHarness, *f.ran = nil, nil
			f.mustRun("", uninstall...)

			if !f.ranMatching(removal) {
				t.Errorf("after a failed install uninstall ran %q", *f.ran)
			}
		})
	}
}

// TestInstallRecordsAMarketplaceAddedLater: the first run could not add Claude
// Code's marketplace and the second did, so it is hep's to remove.
func TestInstallRecordsAMarketplaceAddedLater(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.failsOn("plugin marketplace add", false)

	if _, stderr, code := f.run("", "install", "--harness", "claude-code"); code != int(exit.Failure) {
		t.Fatalf("a failed install = %d, %q", code, stderr)
	}

	f.onHarness = nil
	f.mustRun("", "install", "--harness", "claude-code")
	f.mustRun("", "uninstall", "--harness", "claude-code")

	if !f.ranMatching("claude plugin marketplace remove hepos") {
		t.Errorf("uninstall left the marketplace; ran %q", *f.ran)
	}
}

// TestInstallNamesADoubledPlugin: the person's own copy beside the published one
// is named, by the install and in status.
func TestInstallNamesADoubledPlugin(t *testing.T) {
	t.Parallel()

	const config = ".config/opencode/opencode.json"

	f := newFixture(t)
	f.mustRun("", "install", "--harness", "opencode")

	checkout := f.path("src/hep-plugins/opencode/hep-qa")
	f.write("src/hep-plugins/opencode/hep-qa/package.json", `{"name":"@hepos/hep-qa-opencode","version":"0.1.0"}`)
	f.write(config, strings.Replace(f.read(config), "\"github:", "\""+checkout+"\", \"github:", 1))

	if _, stderr, _ := f.run("", "install", "--harness", "opencode"); !strings.Contains(stderr,
		"hep: OpenCode has the hepos plugin twice: ") {
		t.Errorf("install: %q", stderr)
	}

	if status := f.mustRun("", "status"); !strings.Contains(status, "there twice: ") {
		t.Errorf("status: %s", status)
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
	if !strings.Contains(status, "outdated") {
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
