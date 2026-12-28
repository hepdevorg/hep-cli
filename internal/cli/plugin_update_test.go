package cli_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// everyUpdate are the tools' own update commands of the QA plugin; the prod ones
// name hep and no Pi branch.
var everyUpdate = []string{
	"omp plugin marketplace update hepos", "omp plugin upgrade hep-qa@hepos",
	"omp --profile work plugin marketplace update hepos", "omp --profile work plugin upgrade hep-qa@hepos",
	"claude plugin marketplace update hepos", "claude plugin update hep-qa@hepos",
	"codex plugin marketplace upgrade hepos",
	"opencode plugin update github:hepdevorg/hep-plugins#main::path:opencode/hep-qa",
	"pi update git:github.com/hepdevorg/hep-plugins",
	"copilot plugin update hep-qa@hepos",
	"grok plugin update hep-qa",
	"agy plugin install https://github.com/hepdevorg/hep-plugins/tree/main/antigravity/hep-qa",
	"kiro-cli powers install ",
}

// TestInstallUpdatesThePlugin: a plugin older than the newest release is an
// update in every tool, with one lookup for all of them, and hep installs it
// with the tool's own command. A newest one starts nothing.
func TestInstallUpdatesThePlugin(t *testing.T) {
	t.Parallel()

	for _, env := range []string{"qa", "prod"} {
		f := newFixture(t)
		f.withEveryTool()
		f.write(".omp/profiles/work/agent/config.yml", "")
		f.login()
		f.pluginVersion = "0.18.0"
		before := f.snapshot()

		install := []string{"install", "--yes", "--env", env, "--omp-profile", "all"}
		install = append(install, "--harness", "omp,claude-code,codex,opencode,pi,copilot,grok,antigravity,kiro")
		f.mustRun("", install...)

		settings := f.snapshot()
		f.plugins, f.pluginVersion, *f.ran = newFakeReleases("v0.19.0"), "0.19.0", nil

		report := setupJSON(t, f.mustRun("", append(install, "--dry-run", "--json")...))
		for _, tool := range report.Harnesses {
			if tool.State != "update" {
				t.Errorf("%s: %s is %s", env, tool.ID, tool.State)
			}
		}

		if len(report.Harnesses) != 10 || len(*f.ran) != 0 {
			t.Errorf("%s: a dry run reports %d tools and ran %q", env, len(report.Harnesses), *f.ran)
		}

		stdout := f.mustRun("", install...)
		if strings.Count(stdout, "updated") != 10 {
			t.Errorf("%s: the update says:\n%s", env, stdout)
		}

		if asked := f.plugins.asked.Load(); asked != 2 {
			t.Errorf("%s: %d lookups in two runs", env, asked)
		}

		for _, want := range everyUpdate {
			if env == "prod" {
				want = strings.ReplaceAll(want, "hep-qa", "hep")
			}

			if !f.ranMatching(want) {
				t.Errorf("%s: never ran %q: %q", env, want, *f.ran)
			}
		}

		*f.ran = nil
		if stdout = f.mustRun("", install...); strings.Count(stdout, "already up to date") != 10 || len(*f.ran) != 0 {
			t.Errorf("%s: once updated, hep ran %q and says:\n%s", env, *f.ran, stdout)
		}

		// Nothing is there twice, and hep still knows what it installed.
		for _, file := range []string{".pi/agent/settings.json", ".config/opencode/opencode.json", claudeSettingsFile} {
			if f.read(file) != settings[file] {
				t.Errorf("%s: %s is now %s", env, file, f.read(file))
			}
		}

		f.mustRun("", "uninstall", "--env", env, "--yes")
		assertSame(t, before, withoutManifest(f.snapshot()), "uninstall")
	}
}

// TestInstallChecksTheUpdate: an update that changed nothing fails that tool, with
// the command for the person, and the others go on.
func TestInstallChecksTheUpdate(t *testing.T) {
	t.Parallel()

	for tool, byHand := range map[string]string{
		"codex":  "codex plugin marketplace upgrade hepos",
		"claude": "claude plugin marketplace update hepos && claude plugin update hep-qa@hepos",
	} {
		f := newFixture(t)
		f.plugins = newFakeReleases("v0.11.3")
		f.login()
		f.pluginVersion = "0.11.3"

		harness := strings.Replace(tool, "claude", "claude-code", 1)
		install := []string{"install", "--yes", "--harness", "pi," + harness}
		f.mustRun("", install...)

		f.plugins, f.pluginVersion, f.stuck = nil, "0.18.0", tool

		stdout, _, code := f.run("", install...)
		if code != int(exit.Failure) || !strings.Contains(stdout, "still has 0.11.3") ||
			!strings.Contains(stdout, "run `"+byHand+"`") || !strings.Contains(squash(stdout), squash("Pi updated")) {
			t.Errorf("%s = %d:\n%s", tool, code, stdout)
		}

		// The command itself failed.
		f.stuck = ""
		f.onHarness = func(name string, _ []string) error {
			if name == tool {
				return errors.New("no network")
			}

			return nil
		}

		stdout, _, code = f.run("", install...)
		if code != int(exit.Failure) || !strings.Contains(stdout, "no network") || !strings.Contains(stdout, byHand) {
			t.Errorf("%s offline = %d:\n%s", tool, code, stdout)
		}
	}
}

// TestInstallAsksEachTime: a release that came out since the last run is not
// missed, and a lookup that fails forgets nothing and is said.
func TestInstallAsksEachTime(t *testing.T) {
	t.Parallel()

	const could = "hep: could not look up the newest hepos plugin; the newest hep knows of is 0.19.0"

	f := newFixture(t)
	install := []string{"install", "--yes", "--harness", "pi,codex"}
	f.mustRun("", install...)

	f.plugins, f.pluginVersion = newFakeReleases("v0.19.0"), "0.19.0"
	if stdout := f.mustRun("", install...); strings.Count(stdout, "updated") != 2 {
		t.Errorf("a new release:\n%s", stdout)
	}

	f.plugins.err = errors.New("no network")

	stdout, stderr, code := f.run("", install...)
	if code != 0 || strings.Count(stdout, "already up to date") != 2 || strings.Count(stderr, could) != 1 {
		t.Errorf("offline = %d, %q:\n%s", code, stderr, stdout)
	}

	// What hep knew still counts.
	f.putPackage(".codex/plugins/cache/hepos/hep-qa/local", ".codex-plugin/plugin.json")
	f.write(".codex/plugins/cache/hepos/hep-qa/local/version", "0.18.0\n")

	if status := f.mustRun("", "status"); strings.Count(status, "outdated") != 1 {
		t.Errorf("status forgot the release:\n%s", status)
	}

	if stdout = f.mustRun("", install...); !strings.Contains(squash(stdout), squash("Codex updated")) {
		t.Errorf("offline, with an old plugin:\n%s", stdout)
	}
}

// TestInstallEndsAtTheNewest: Claude Code installs from the copy of the
// marketplace it has, so hep updates right away.
func TestInstallEndsAtTheNewest(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.write(claudeKnownFile, `{"hepos":{"source":{"source":"github","repo":"`+pluginRepo+`"}}}`+"\n")
	f.plugins, f.pluginVersion = newFakeReleases("v0.19.0"), "0.18.0"
	f.onHarness = func(_ string, args []string) error {
		if strings.Join(args, " ") == "plugin marketplace update hepos" {
			f.pluginVersion = "0.19.0"
		}

		return nil
	}

	install := []string{"install", "--yes", "--harness", "claude-code"}
	if stdout := f.mustRun("", install...); !strings.Contains(stdout, "installed") ||
		!f.ranMatching("claude plugin update "+qaPlugin) {
		t.Errorf("hep ran %q and says:\n%s", *f.ran, stdout)
	}

	*f.ran = nil
	if stdout := f.mustRun("", install...); !strings.Contains(stdout, "already up to date") || len(*f.ran) != 0 {
		t.Errorf("hep ran %q again and says:\n%s", *f.ran, stdout)
	}
}

// TestInstallBeforeThePluginIsOut: a hep released before the plugin it needs says
// so, and blames no tool.
func TestInstallBeforeThePluginIsOut(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withEveryTool()
	f.login()
	f.plugins, f.pluginVersion = newFakeReleases("v0.12.0"), "0.12.0"

	for _, says := range []string{"installed", "already up to date"} {
		stdout, stderr, code := f.run("", "install", "--yes")
		if code != 0 || strings.Count(stdout, says) != 9 ||
			strings.Count(stderr, "the hepos plugin 0.18.0 this hep needs is not published yet") != 1 {
			t.Errorf("%s = %d, %q:\n%s", says, code, stderr, stdout)
		}
	}
}

// TestInstallLeavesAPin: a plugin the person keeps at a tag stays, in one line.
func TestInstallLeavesAPin(t *testing.T) {
	t.Parallel()

	for tool, file := range map[string]string{"pi": ".pi/agent/settings.json", "opencode": ".config/opencode/opencode.json"} {
		f := newFixture(t)
		content := map[string]string{
			"pi":       `{"packages":["git:github.com/` + pluginRepo + `@hep--v0.11.3"]}`,
			"opencode": `{"plugins":["github:` + pluginRepo + `#hep--v0.11.3::path:opencode/hep"]}`,
		}[tool]
		f.write(file, content)
		f.write(".pi/agent/git/github.com/"+pluginRepo+"/package.json", `{"name":"@hepos/hep-pi","version":"0.11.3"}`)

		for range 2 {
			stdout := f.mustRun("", "install", "--yes", "--env", "prod", "--harness", tool)
			if !strings.Contains(stdout, "its hepos plugin stays at hep--v0.11.3, as you set it") || len(*f.ran) != 0 ||
				f.read(file) != content {
				t.Errorf("%s ran %q, has %s and says:\n%s", tool, *f.ran, f.read(file), stdout)
			}
		}

		if stdout := f.mustRun("", "uninstall", "--yes", "--env", "prod", "--harness", tool); !strings.Contains(stdout,
			"as you keep it at hep--v0.11.3") || f.read(file) != content {
			t.Errorf("uninstall:\n%s", stdout)
		}

		if status := f.mustRun("", "status", "--env", "prod"); !strings.Contains(status, "stays at hep--v0.11.3") {
			t.Errorf("status:\n%s", status)
		}
	}
}

// TestPluginReleaseLookups: the status and a run without the plugin look nothing
// up; the status uses what the last install found.
func TestPluginReleaseLookups(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "install", "--yes", "--harness", "pi")

	f.plugins = newFakeReleases("v0.19.0")
	f.mustRun("", "install", "--yes", "--harness", "pi", "--no-plugin")
	f.mustRun("", "uninstall", "--dry-run", "--yes")

	if status := f.mustRun("", "status"); strings.Contains(status, "outdated") || f.plugins.asked.Load() != 0 {
		t.Errorf("%d lookups, and status says:\n%s", f.plugins.asked.Load(), status)
	}

	f.mustRun("", "install", "--dry-run", "--yes", "--harness", "pi")

	status := f.mustRun("", "status")
	if !strings.Contains(status, "0.18.0") || !strings.Contains(status, "outdated; run `hep install --env qa`") {
		t.Errorf("status = %s", status)
	}

	if asked := f.plugins.asked.Load(); asked != 1 {
		t.Errorf("%d lookups", asked)
	}
}

// TestInstallLeavesThePersonsOldPlugin: hep updates no plugin from a source of
// the person's own.
func TestInstallLeavesThePersonsOldPlugin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write("src/pi/hep-qa/package.json", `{"name":"@hepos/hep-qa-pi","version":"0.1.0"}`)
	f.write(".pi/agent/settings.json", `{"packages":["../../src/pi/hep-qa"]}`)
	f.mustRun("", "install", "--yes", "--harness", "pi")

	if stdout := f.mustRun("", "install", "--yes", "--harness", "pi"); len(*f.ran) != 0 ||
		!strings.Contains(stdout, "Pi  its hepos plugin stays, from a source of your own") {
		t.Errorf("hep ran %q and says:\n%s", *f.ran, stdout)
	}
}

// TestInstallBeforeGrokIsOut: a published plugin without a folder for the tool is not
// something to try again.
func TestInstallBeforeGrokIsOut(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	writeExecutable(t, f.path("bin/grok"))
	f.onHarness = func(name string, _ []string) error {
		if name == "grok" {
			return errors.New("Error: install failed: subdirectory 'grok/hep-qa' not found in source")
		}

		return nil
	}

	stdout, stderr, code := f.run("", "install", "--yes", "--harness", "grok,pi")
	if code != int(exit.Blocked) || !strings.Contains(stdout, "hepos's plugin for Grok Build is not out yet") ||
		strings.Contains(stdout+stderr, "again") || !strings.Contains(squash(stdout), squash("+ Pi installed")) {
		t.Errorf("install = %d, %q:\n%s", code, stderr, stdout)
	}
}

// TestStatusOfAPluginTooOldForThisHep: what an install found before the plugin this
// hep needs was out does not make an older one current.
func TestStatusOfAPluginTooOldForThisHep(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.plugins, f.pluginVersion = newFakeReleases("v0.17.0"), "0.17.0"
	f.mustRun("", "install", "--yes", "--harness", "pi")

	if status := f.mustRun("", "status"); !strings.Contains(status, "0.17.0") ||
		!strings.Contains(status, "outdated; run `hep install --env qa`") {
		t.Errorf("status = %s", status)
	}
}
