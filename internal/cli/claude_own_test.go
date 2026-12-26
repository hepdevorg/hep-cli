package cli_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// ownMarketplaces are hepos marketplaces of the person's own, as Claude Code
// 2.1.358 records them in its settings and its list, and what hep says of the plugin.
var ownMarketplaces = map[string]struct{ entry, says string }{
	"a tag": {
		`{"source":{"ref":"hep--v0.11.3","repo":"hepdevorg/hep-plugins","source":"github"}}`,
		"its hepos plugin stays at hep--v0.11.3, as you set it",
	},
	"a fork": {
		`{"source":{"repo":"me/hep-plugins","source":"github"}}`, "its hepos plugin stays, from a source of your own",
	},
	"a checkout": {
		`{"source":{"path":"/src/hep-plugins","source":"directory"}}`,
		"its hepos plugin stays, from a source of your own",
	},
}

// ownClaude is a Claude Code whose hepos marketplace is the person's own, with the
// QA plugin when plugins has it.
func (f *fixture) ownClaude(entry, plugins string) {
	f.t.Helper()

	f.write(claudeKnownFile, `{"hepos":`+entry+"}\n")
	f.write(".claude/plugins/installed_plugins.json", `{"version":2,"plugins":{`+plugins+"}}\n")

	if !f.exists(claudeSettingsFile) {
		f.write(claudeSettingsFile, "{}\n")
	}

	f.declare(entry)

	if plugins != "" {
		f.editJSON(claudeSettingsFile, true, "enabledPlugins", qaPlugin)
	}
}

const oldQA = `"hep-qa@hepos":[{"scope":"user","version":"0.11.3"}]`

// TestClaudeKeepsOwnMarketplace: hep runs no command of Claude Code's and changes
// neither the entry nor the plugin where the marketplace is the person's own, also
// when hep had set both up before; the models come and go, and one line says it.
func TestClaudeKeepsOwnMarketplace(t *testing.T) {
	t.Parallel()

	install := []string{"install", "--yes", "--harness", "claude-code", "--auth", "key", "--key-stdin"}

	for name, own := range ownMarketplaces {
		for _, before := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				f := newFixture(t)
				f.models = claudeModelList
				f.write(claudeSettingsFile, `{"theme": "dark"}`+"\n")

				if before {
					if _, stderr, code := f.run(testKey, install...); code != 0 {
						t.Fatalf("install = %d: %s", code, stderr)
					}
				}

				f.ownClaude(own.entry, oldQA)

				*f.ran = nil

				kept := func(what string) {
					t.Helper()

					if got := f.marketplace(); got != own.entry || len(*f.ran) != 0 ||
						!strings.Contains(f.read(claudeSettingsFile), qaPlugin) {
						t.Errorf("before %v: %s ran %q and left %s", before, what, *f.ran, f.read(claudeSettingsFile))
					}
				}

				dry, _, code := f.run(testKey, append(install, "--dry-run")...)
				if code != 0 || strings.Contains(dry, "would run") || strings.Contains(dry, "extraKnownMarketplaces") {
					t.Errorf("a dry run = %d:\n%s", code, dry)
				}

				for _, run := range []string{"an install", "a second install"} {
					stdout, stderr, code := f.run(testKey, install...)
					if code != 0 || !strings.Contains(stdout, own.says) {
						t.Errorf("%s = %d, %q:\n%s", run, code, stderr, stdout)
					}

					kept(run)
				}

				if !strings.Contains(f.read(claudeSettingsFile), "apiKeyHelper") {
					t.Errorf("no models: %s", f.read(claudeSettingsFile))
				}

				if _, stderr, code := f.run("", "uninstall", "--yes", "--harness", "claude-code"); code != 0 {
					t.Errorf("uninstall = %d: %s", code, stderr)
				}

				kept("an uninstall")

				if settings := f.read(claudeSettingsFile); strings.Contains(settings, "apiKeyHelper") ||
					!strings.Contains(settings, "dark") {
					t.Errorf("uninstall left %s", settings)
				}
			})
		}
	}
}

// TestClaudeRepairsReplacedEntry: an earlier hep wrote its entry over the person's,
// so Claude Code loads the plugin no more. That entry goes, as hep wrote it.
func TestClaudeRepairsReplacedEntry(t *testing.T) {
	t.Parallel()

	for name, own := range ownMarketplaces {
		f := newFixture(t)
		f.login()
		f.mustRun("", "install", "--yes", "--harness", "claude-code")

		if !strings.Contains(f.marketplace(), pluginRepo) {
			t.Fatalf("the entry is %s", f.marketplace())
		}

		f.write(claudeKnownFile, `{"hepos":`+own.entry+"}\n")
		f.mustRun("", "install", "--yes", "--harness", "claude-code")

		if settings := f.read(claudeSettingsFile); strings.Contains(settings, "extraKnownMarketplaces") ||
			!strings.Contains(settings, qaPlugin) {
			t.Errorf("%s: %s", name, settings)
		}
	}
}

// TestClaudeOwnMarketplaceWithoutPlugin: hep installs nothing from it, and says how
// to.
func TestClaudeOwnMarketplaceWithoutPlugin(t *testing.T) {
	t.Parallel()

	const says = "its hepos marketplace is your own and stays; to add the plugin from it, run " +
		"`claude plugin install hep-qa@hepos`"

	f := newFixture(t)
	f.login()
	f.ownClaude(ownMarketplaces["a checkout"].entry, "")

	for range 2 {
		if stdout := f.mustRun("", "install", "--yes", "--harness", "claude-code"); !strings.Contains(stdout, says) ||
			len(*f.ran) != 0 {
			t.Errorf("hep ran %q and says:\n%s", *f.ran, stdout)
		}
	}

	if status := f.mustRun("", "status"); !strings.Contains(status, says) {
		t.Errorf("status:\n%s", status)
	}
}

// TestFailureLineIsNoStackTrace: of a tool's output hep shows the error.
func TestFailureLineIsNoStackTrace(t *testing.T) {
	t.Parallel()

	for output, says := range map[string]string{
		"Updating…\nError: Port 1 is in use\n    at <anonymous> (chunk.js:2:16)\n    at reap (chunk.js:3:1)\n  }\n}\n": "Error: " +
			"Port 1 is in use",
		"Cloning…\nfatal: no such host\n  at clone (git.js:1)\n": "fatal: no such host",
		"error: first\nError: last\nSee the log\n":               "Error: last",
	} {
		f := newFixture(t)
		f.onHarness = func(string, []string) error { return errors.New(output) }

		stdout, _, code := f.run("", "install", "--yes", "--harness", "pi")
		if code != int(exit.Failure) || !strings.Contains(stdout, "failed ("+says+")") {
			t.Errorf("%q = %d:\n%s", output, code, stdout)
		}
	}
}

// hepForms are hepos marketplaces from hep's own repository as Claude Code 2.1.358
// records them for the ways to add one.
var hepForms = map[string]string{
	"a URL":    `{"source":{"source":"git","url":"https://github.com/hepdevorg/hep-plugins.git"}}`,
	"a branch": `{"source":{"ref":"main","repo":"hepdevorg/hep-plugins","source":"github"}}`,
	"sparse": `{"source":{"repo":"hepdevorg/hep-plugins","source":"github",` +
		`"sparsePaths":[".claude-plugin","plugins"]}}`,
}

// claudeRefusesAdd is Claude Code with a hepos marketplace in another form: it adds
// no other, and neither installs nor updates while the settings' entry names
// another source.
func (f *fixture) claudeRefusesAdd(form string) {
	f.onHarness = func(_ string, args []string) error {
		if strings.Contains(strings.Join(args, " "), "marketplace add") {
			return errors.New("already added from another source")
		}

		if entry := f.marketplace(); entry != "null" && entry != form {
			return errors.New("its source doesn't match")
		}

		return nil
	}
}

// breakEntry is an earlier hep's install: hep's short form in the settings, for a
// marketplace Claude Code has in another.
func (f *fixture) breakEntry() {
	f.t.Helper()

	known := f.read(claudeKnownFile)
	f.remove(claudeKnownFile)
	f.mustRun("", "install", "--yes", "--harness", "claude-code")
	f.write(claudeKnownFile, known)

	if f.marketplace() != movedAuto {
		f.t.Fatalf("the entry is %s", f.marketplace())
	}
}

// TestClaudeKeepsMarketplaceForm: hep adds no marketplace where Claude Code has one
// from hep's repository, writes the source it has it from, also over the entry of an
// earlier hep, updates the plugin, and an uninstall brings the person's entry back.
func TestClaudeKeepsMarketplaceForm(t *testing.T) {
	t.Parallel()

	const current = `"hep-qa@hepos":[{"scope":"user","version":"0.13.0"}]`

	for name, form := range hepForms {
		for state, plugins := range map[string]string{"missing": "", "outdated": oldQA, "current": current} {
			for _, broken := range []bool{false, true} {
				if broken && plugins == "" {
					continue
				}

				t.Run(name+"/"+state, func(t *testing.T) {
					t.Parallel()

					f := newFixture(t)
					f.login()
					f.ownClaude(form, current)

					if broken {
						f.breakEntry()

						if status := f.mustRun("", "status"); !strings.Contains(status, "not loaded") {
							t.Errorf("broken status:\n%s", status)
						}
					}

					f.write(".claude/plugins/installed_plugins.json", `{"version":2,"plugins":{`+plugins+"}}\n")

					f.claudeRefusesAdd(form)

					*f.ran = nil
					want := strings.Replace(form, `{"source"`, `{"autoUpdate":true,"source"`, 1)

					if dry := f.mustRun(
						"",
						"install",
						"--yes",
						"--harness",
						"claude-code",
						"--dry-run",
					); strings.Contains(
						dry,
						"marketplace add",
					) {
						t.Errorf("a dry run:\n%s", dry)
					}

					first := f.mustRun("", "install", "--yes", "--harness", "claude-code")
					ran := strings.Join(*f.ran, "\n")

					if f.marketplace() != want || strings.Contains(ran, "marketplace add") ||
						(state != "current" && ran == "") || (state == "current" && broken && ran != "") || strings.Contains(first, "up to date") {
						t.Errorf("broken %v: hep ran %q, wrote %s and says:\n%s", broken, ran, f.marketplace(), first)
					}

					*f.ran = nil

					if again := f.mustRun("", "install", "--yes", "--harness", "claude-code"); len(*f.ran) != 0 ||
						!strings.Contains(again, "already up to date") {
						t.Errorf("broken %v: again hep ran %q and says:\n%s", broken, *f.ran, again)
					}

					if status := f.mustRun("", "status"); strings.Contains(status, "not loaded") {
						t.Errorf("status:\n%s", status)
					}

					f.mustRun("", "uninstall", "--yes", "--harness", "claude-code")

					if f.marketplace() != form {
						t.Errorf("broken %v: uninstall left %s", broken, f.marketplace())
					}
				})
			}
		}
	}
}

// TestClaudeEntryLostIsAnError: hep takes the entry out of the settings while Claude
// Code updates the plugin. When it cannot write it back, the run fails and names the
// copy of the settings.
func TestClaudeEntryLostIsAnError(t *testing.T) {
	t.Parallel()

	const current = `"hep-qa@hepos":[{"scope":"user","version":"0.13.0"}]`

	f := newFixture(t)
	f.login()
	f.ownClaude(hepForms["a URL"], current)
	f.breakEntry()
	f.write(".claude/plugins/installed_plugins.json", `{"version":2,"plugins":{`+oldQA+"}}\n")

	f.onHarness = func(_ string, args []string) error {
		if strings.Contains(strings.Join(args, " "), "plugin update") {
			f.write(claudeSettingsFile, "{ not finished")
		}

		return nil
	}

	_, stderr, code := f.run("", "install", "--yes", "--harness", "claude-code")
	if code == 0 || !strings.Contains(stderr, "the settings from before are in") {
		t.Errorf("exit %d: %s", code, stderr)
	}
}
