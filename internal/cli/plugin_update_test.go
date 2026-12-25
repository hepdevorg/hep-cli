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
		f.pluginVersion = "0.12.1"
		before := f.snapshot()

		install := []string{"install", "--yes", "--env", env, "--omp-profile", "all"}
		install = append(install, "--harness", "omp,claude-code,codex,opencode,pi,copilot,antigravity,kiro")
		f.mustRun("", install...)

		settings := f.snapshot()
		f.plugins, f.pluginVersion, *f.ran = newFakeReleases("v0.13.0"), "0.13.0", nil

		report := setupJSON(t, f.mustRun("", append(install, "--dry-run", "--json")...))
		for _, tool := range report.Harnesses {
			if tool.State != "update" {
				t.Errorf("%s: %s is %s", env, tool.ID, tool.State)
			}
		}

		if len(report.Harnesses) != 9 || len(*f.ran) != 0 {
			t.Errorf("%s: a dry run reports %d tools and ran %q", env, len(report.Harnesses), *f.ran)
		}

		stdout := f.mustRun("", install...)
		if strings.Count(stdout, "updated") != 9 {
			t.Errorf("%s: the update says:\n%s", env, stdout)
		}

		if asked := f.plugins.asked.Load(); asked != 1 {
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
		if stdout = f.mustRun("", install...); strings.Count(stdout, "already up to date") != 9 || len(*f.ran) != 0 {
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
		f.login()
		f.pluginVersion = "0.11.3"

		harness := strings.Replace(tool, "claude", "claude-code", 1)
		install := []string{"install", "--yes", "--harness", "pi," + harness}
		f.mustRun("", install...)

		f.pluginVersion, f.stuck = "0.12.1", tool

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

// TestInstallWithoutTheRelease: when the newest release cannot be looked up, the
// oldest plugin this hep works with decides.
func TestInstallWithoutTheRelease(t *testing.T) {
	t.Parallel()

	for version, says := range map[string]string{"0.12.0": "Pi updated", "0.12.1": "Pi already up to date"} {
		f := newFixture(t)
		f.pluginVersion = version
		f.mustRun("", "install", "--yes", "--harness", "pi")
		f.pluginVersion = ""

		if stdout := f.mustRun(
			"",
			"install",
			"--yes",
			"--harness",
			"pi",
		); !strings.Contains(
			squash(stdout),
			squash(says),
		) {
			t.Errorf("with %s:\n%s", version, stdout)
		}
	}
}

// TestPluginReleaseLookups: only an install that sets up the plugin looks the
// newest release up; the status uses what the last one found.
func TestPluginReleaseLookups(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.plugins = newFakeReleases("v0.13.0")
	f.mustRun("", "install", "--yes", "--harness", "pi")

	if status := f.mustRun("", "status"); strings.Contains(status, "outdated") {
		t.Errorf("status knows a release nobody looked up:\n%s", status)
	}

	f.mustRun("", "install", "--yes", "--harness", "pi", "--no-plugin")
	f.mustRun("", "uninstall", "--dry-run", "--yes")

	if asked := f.plugins.asked.Load(); asked != 0 {
		t.Fatalf("%d lookups", asked)
	}

	f.mustRun("", "install", "--dry-run", "--yes", "--harness", "pi")

	status := f.mustRun("", "status")
	if !strings.Contains(status, "0.12.1") || !strings.Contains(status, "outdated; run `hep install --env qa`") {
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

	if stdout := f.mustRun(
		"",
		"install",
		"--yes",
		"--harness",
		"pi",
	); !strings.Contains(
		stdout,
		"already up to date",
	) ||
		len(*f.ran) != 0 {
		t.Errorf("hep ran %q and says:\n%s", *f.ran, stdout)
	}
}
