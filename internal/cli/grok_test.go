package cli_test

import (
	"os"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/edit"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const grokFile = ".grok/config.toml"

// earlierGrok makes the install the one of an earlier build of hep, which wrote
// hepos's models beside theirs in Grok Build's file.
func (f *fixture) earlierGrok(theirs string) {
	f.t.Helper()

	const manifestFile = ".config/hep/gateway/install.json"

	content := []byte(theirs)

	var values []gateway.ValueRecord

	for _, table := range []struct {
		value string
		path  []string
	}{
		{`{"command":"hep","args":["gateway","token"]}`, []string{"auth_provider", "hep-qa-infra"}},
		{`{"base_url":"https://gw.llm.qa.hep.dev/v1","auth_provider":"hep-qa-infra"}`, []string{"model_providers", "hep-qa-infra"}},
		{`{"model":"gpt-5.5","model_provider":"hep-qa-infra"}`, []string{"model", "hep-qa-infra/gpt-5.5"}},
	} {
		var err error
		if content, err = edit.TOMLSetTable(content, []byte(table.value), table.path...); err != nil {
			f.t.Fatal(err)
		}

		raw, _, err := edit.TOMLGetTable(content, table.path...)
		if err != nil {
			f.t.Fatal(err)
		}

		values = append(
			values,
			gateway.ValueRecord{Kind: gateway.KindTOMLTable, Path: table.path, Hash: sha(string(raw))},
		)
	}

	f.write(grokFile, string(content))

	if !f.exists(manifestFile) {
		f.write(manifestFile, `{"version":4,"installs":{}}`)
	}

	f.editManifest(func(manifest *gateway.Manifest) {
		manifest.Installs["gateway/qa/grok"] = &gateway.Install{
			Product: "gateway", Env: "qa", Harness: "grok", Auth: "login", SignIn: "hep", Scope: "user",
			Files: map[string]*gateway.FileRecord{f.path(grokFile): {
				Existed: theirs != "", Pristine: true, Mode: 0o600, Target: f.path(grokFile),
				Written: sha(string(content)), Values: values,
			}},
		}
	})
}

// TestGrokGetsNoModels: Grok Build gets the plugin and skills alone, and wherever
// a person looks hep says that hepos models come later, not that one is at fault.
func TestGrokGetsNoModels(t *testing.T) {
	t.Parallel()

	const later = "hepos models are not in Grok Build yet"

	f := newFixture(t)
	writeExecutable(t, f.path("bin/grok"))
	f.login()

	install := []string{"install", "--harness", "grok"}

	if out := f.mustRun("", append(install, "--yes", "--dry-run")...); !strings.Contains(out, "note: "+later+"\n") {
		t.Errorf("dry run:\n%s", out)
	}

	f.confirmAfter(func() {})

	stdout, stderr, code := f.run("", install...)
	if code != 0 || !strings.Contains(stderr, "new, no hepos models yet") ||
		!strings.Contains(stderr, "Note: "+later+".\n") ||
		!strings.Contains(stderr, "keeps its own models.") ||
		!strings.Contains(stdout, "+ Grok Build  installed, no hepos models yet\n") ||
		strings.Contains(stderr, "gateway refresh") {
		t.Errorf("install = %d, %q:\n%s", code, stderr, stdout)
	}

	f.noTerminal()

	if got := f.read(grokFile); got != "[plugins]\nenabled = ['hep-qa']\n" {
		t.Errorf("Grok's file has\n%s", got)
	}

	if out := f.mustRun("", append(install, "--yes")...); !strings.Contains(out, "already up to date") {
		t.Errorf("second install:\n%s", out)
	}

	if out := f.mustRun("", "status"); !strings.Contains(out, "ok; "+later+"\n") || strings.Contains(out, "problem") {
		t.Errorf("status:\n%s", out)
	}

	if out := f.mustRun(
		"",
		"doctor",
		"--harness",
		"grok",
	); !strings.Contains(
		out,
		"This is no fault: "+later+". It keeps its own.",
	) {
		t.Errorf("doctor:\n%s", out)
	}

	for _, args := range [][]string{
		{"gateway", "refresh", "--harness", "grok"}, append(install, "--no-plugin", "--yes"),
	} {
		if _, stderr, code = f.run("", args...); code == 0 || !strings.Contains(stderr, later) {
			t.Errorf("%q = %d, %q", args, code, stderr)
		}
	}

	f.grokVersion = "grok 1.0.116 (d45bc0d81417)"

	if _, stderr, code = f.run("", append(install, "--yes")...); code != int(exit.Blocked) ||
		!strings.Contains(stderr, "too old; hep needs 2.0.25 or later") {
		t.Errorf("an earlier Grok = %d, %q", code, stderr)
	}
}

// TestGrokEarlierModelsGo: what an earlier build of hep wrote goes with the next
// install as with an uninstall; what the person changed since stays, and is named.
func TestGrokEarlierModelsGo(t *testing.T) {
	t.Parallel()

	const theirs = "# mine\n[model.mine]\nmodel = \"m\" # keep\n"

	for _, before := range []string{"", theirs} {
		f := newFixture(t)
		writeExecutable(t, f.path("bin/grok"))
		f.earlierGrok(before)

		if out := f.mustRun("", "status"); !strings.Contains(out, "takes out those an earlier hep wrote") {
			t.Errorf("status:\n%s", out)
		}

		if out := f.mustRun(
			"",
			"install",
			"--harness",
			"grok",
			"--yes",
			"--dry-run",
		); !strings.Contains(
			out,
			"-auth_provider.hep-qa-infra",
		) {
			t.Errorf("dry run:\n%s", out)
		}

		f.mustRun("", "install", "--harness", "grok", "--yes")

		if got := f.read(
			grokFile,
		); !strings.HasPrefix(got, before) || strings.Contains(got, "infra") ||
			!strings.Contains(got, "'hep-qa'") && !strings.Contains(got, `"hep-qa"`) {
			t.Errorf("install left\n%s", got)
		}

		if out := f.mustRun("", "install", "--harness", "grok", "--yes"); !strings.Contains(out, "already up to date") {
			t.Errorf("second install:\n%s", out)
		}

		f.mustRun("", "uninstall", "--yes")

		if before == "" && f.exists(grokFile) || before != "" && f.read(grokFile) != before {
			t.Error("uninstall did not leave the file as it was")
		}

		f.earlierGrok(before)
		f.mustRun("", "uninstall", "--yes")

		if before == "" && f.exists(grokFile) || before != "" && f.read(grokFile) != before {
			t.Error("uninstall alone left hepos's models")
		}
	}

	f := newFixture(t)
	writeExecutable(t, f.path("bin/grok"))
	f.earlierGrok(theirs)
	f.write(grokFile, strings.Replace(f.read(grokFile), `model = "gpt-5.5"`, `model = "other"`, 1))

	_, stderr, code := f.run("", "install", "--harness", "grok", "--yes")
	if code != 0 || !strings.Contains(stderr, "you changed the hepos models in Grok Build, so hep left them") ||
		!strings.Contains(f.read(grokFile), `"other"`) {
		t.Errorf("a changed model = %d, %q", code, stderr)
	}

	if out := f.mustRun(
		"",
		"status",
	); !strings.Contains(
		out,
		"`hep install --harness grok --env qa --force` takes out",
	) {
		t.Errorf("status with a changed model:\n%s", out)
	}

	if out := f.mustRun("", "install", "--harness", "grok", "--yes", "--dry-run"); !strings.Contains(out,
		"note: you changed the hepos models in Grok Build, so hep left them") {
		t.Errorf("dry run with a changed model:\n%s", out)
	}

	f.grokVersion = "grok 1.0.116 (d45bc0d81417)"

	if out := f.mustRun(
		"",
		"status",
	); !strings.Contains(
		out,
		"`hep uninstall --harness grok --env qa --force` takes out",
	) {
		t.Errorf("status with an earlier Grok:\n%s", out)
	}

	f.grokVersion = ""

	f.mustRun("", "install", "--harness", "grok", "--yes", "--force")

	if got := f.read(grokFile); strings.Contains(got, "infra") {
		t.Errorf("--force left\n%s", got)
	}
}

// TestGrokBrokenFileStopsGrokAlone: a file hep cannot read, with models of an
// earlier build in it, fails Grok Build and no other tool.
func TestGrokBrokenFileStopsGrokAlone(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	writeExecutable(t, f.path("bin/grok"))
	f.earlierGrok("")
	f.write(grokFile, "= broken\n")

	stdout, stderr, code := f.run("", "install", "--harness", "grok,pi", "--yes")
	if code == 0 || !strings.Contains(squash(stdout), squash("+ Pi installed")) ||
		!strings.Contains(stderr, "Grok Build: ") ||
		!strings.Contains(stderr, "config.toml") ||
		!f.exists(".pi/agent/extensions") ||
		f.read(grokFile) != "= broken\n" {
		t.Errorf("install = %d, %q:\n%s", code, stderr, stdout)
	}
}

// TestGrokEarlierKeyStays: models of an earlier build that used the stored key free
// it: hep says that it keeps the key once no other tool uses it.
func TestGrokEarlierKeyStays(t *testing.T) {
	t.Parallel()

	const line = keepsKey + "hepos Gateway; `hep key remove gateway --env qa` deletes it.\n"

	for _, other := range []bool{false, true} {
		f := newFixture(t)
		writeExecutable(t, f.path("bin/grok"))
		f.mustRun(testKey, "install", "--harness", "pi", "--auth", "key", "--key-stdin", "--yes")

		if !other {
			f.mustRun("", "uninstall", "--harness", "pi", "--yes")
		}

		f.earlierGrok("")
		f.editManifest(func(manifest *gateway.Manifest) {
			manifest.Installs["gateway/qa/grok"].Auth, manifest.Installs["gateway/qa/grok"].SignIn = "key", ""
		})

		_, stderr, code := f.run("", "install", "--harness", "grok", "--yes")
		if code != 0 || strings.Contains(stderr, line) == other || f.storedKey() != testKey {
			t.Errorf("other=%v: install = %d, %q", other, code, stderr)
		}

		if _, stderr, _ = f.run("", "install", "--harness", "grok", "--yes"); strings.Contains(stderr, keepsKey) {
			t.Errorf("other=%v: said again: %q", other, stderr)
		}
	}
}

// TestGrokFileComesBack: Grok's own plugin command writes the whole file anew and
// leaves the plugin's name there afterwards. The person's text stays through the
// install, and the file is as it was found after the uninstall.
func TestGrokFileComesBack(t *testing.T) {
	t.Parallel()

	for name, theirs := range map[string]string{
		"none":          "",
		"with comments": "# mine\n[models]\ndefault = \"mine\" # yes\n\n[model.mine]\nmodel = \"m\"\n",
		"with plugins":  "# mine\n[plugins]\nenabled = [\n  \"other\", # keep\n]\npaths = [\"~/p\"]\n",
		"in braces":     "plugins = { enabled = [\"other\"] }\n",
	} {
		f := newFixture(t)
		writeExecutable(t, f.path("bin/grok"))

		if theirs != "" {
			f.write(grokFile, theirs)
		}

		before := f.snapshot()
		install := []string{"install", "--harness", "grok", "--yes"}
		f.mustRun("", install...)

		installed := f.read(grokFile)
		if !strings.Contains(installed, "hep-qa") ||
			name != "in braces" && strings.Count(installed, "#") != strings.Count(theirs, "#") {
			t.Errorf("%s: install left %s", name, installed)
		}

		if out := f.mustRun(
			"",
			install...); !strings.Contains(out, "already up to date") ||
			f.read(grokFile) != installed {
			t.Errorf("%s: second install = %q, %s", name, out, f.read(grokFile))
		}

		if name == "in braces" {
			// Grok's own layout, where hep cannot edit the person's.
			f.mustRun("", "uninstall", "--yes")

			if got := f.read(grokFile); strings.Contains(got, "hep") || !strings.Contains(got, "other") {
				t.Errorf("%s: uninstall left %s", name, got)
			}

			continue
		}

		if diff := f.mustRun("", "uninstall", "--yes", "--dry-run"); !strings.Contains(diff, `"hep-qa"`) {
			t.Errorf("%s: a dry run does not show the name:\n%s", name, diff)
		}

		f.mustRun("", "uninstall", "--yes")
		assertSame(t, before, withoutManifest(f.snapshot()), name+": uninstall")
	}
}

// TestGrokLinkStays: a config.toml in a repository of settings stays a link, also
// where Grok's command puts a file in its place.
func TestGrokLinkStays(t *testing.T) {
	t.Parallel()

	const (
		target = "dotfiles/grok.toml"
		theirs = "# mine\n[ui]\ntheme = \"x\"\n"
	)

	for _, replaces := range []bool{false, true} {
		f := newFixture(t)
		writeExecutable(t, f.path("bin/grok"))
		f.write(target, theirs)
		f.mkdirMode(".grok", 0o700)

		if err := os.Symlink("../"+target, f.path(grokFile)); err != nil {
			t.Fatal(err)
		}

		f.onHarness = func(string, []string) error {
			if !replaces || !f.exists(grokFile) {
				return nil
			}

			body := f.read(grokFile)
			f.remove(grokFile)
			f.write(grokFile, body)

			return nil
		}

		f.mustRun("", "install", "--harness", "grok", "--yes")

		if link, err := os.Readlink(f.path(grokFile)); err != nil || link != "../"+target {
			t.Errorf("replaces=%v: the link is %q, %v", replaces, link, err)
		}

		if got := f.read(target); !strings.HasPrefix(got, theirs) || !strings.Contains(got, `enabled = ["hep-qa"]`) {
			t.Errorf("replaces=%v: the linked file has\n%s", replaces, got)
		}

		f.mustRun("", "uninstall", "--yes")

		if link, err := os.Readlink(f.path(grokFile)); err != nil || link != "../"+target || f.read(target) != theirs {
			t.Errorf("replaces=%v: uninstall left %q, %v:\n%s", replaces, link, err, f.read(target))
		}
	}
}

// TestGrokDefaultModel: the default that Grok's /model saved goes with the
// models only when it is one of hepos's.
func TestGrokDefaultModel(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		saved, own string
		stays      bool
	}{
		"ours":                      {saved: "hep-qa-infra/gpt-5.5"},
		"ours, gone since":          {saved: "hep-qa-infra/old"},
		"the person's":              {saved: "mine", own: "mine", stays: true},
		"the person's, named alike": {saved: "hep-qa-infra/mine", own: "hep-qa-infra/mine", stays: true},
		"another environment's":     {saved: "hep/gpt-5.5", stays: true},
	} {
		f := newFixture(t)
		writeExecutable(t, f.path("bin/grok"))

		own := ""
		if c.own != "" {
			own = "[model.\"" + c.own + "\"]\nmodel = \"m\"\n"
		}

		f.earlierGrok(own)
		f.write(grokFile, f.read(grokFile)+"\n[models]\ndefault = \""+c.saved+"\"\nweb_search = \"x\"\n")

		if diff := f.mustRun("", "uninstall", "--harness", "grok", "--dry-run", "--yes"); !c.stays &&
			!strings.Contains(diff, c.saved) {
			t.Errorf("%s: a dry run does not show it:\n%s", name, diff)
		}

		f.mustRun("", "uninstall", "--harness", "grok", "--yes")

		left := f.read(grokFile)
		if stays := strings.Contains(
			left,
			"default = \""+c.saved,
		); stays != c.stays ||
			!strings.Contains(left, "web_search = \"x\"") {
			t.Errorf("%s: uninstall left %s", name, left)
		}
	}
}

// TestGrokDefaultInAnotherLayout: a default hep cannot take out safely stays and is
// named; everything else goes, without --force.
func TestGrokDefaultInAnotherLayout(t *testing.T) {
	t.Parallel()

	for _, theirs := range []string{
		"models.default = \"hep-qa-infra/gpt-5.5\" # mine\n", "models = { default = \"hep-qa-infra/gpt-5.5\" }\n",
	} {
		f := newFixture(t)
		writeExecutable(t, f.path("bin/grok"))
		f.earlierGrok("")
		f.write(grokFile, theirs+f.read(grokFile))

		const note = "still names one of the hepos models hep takes out as Grok Build's default"

		for _, command := range []string{"uninstall", "install"} {
			if out := f.mustRun("", command, "--yes", "--dry-run", "--harness", "grok"); !strings.Contains(out, note) {
				t.Errorf("%q: the dry run of %s does not say it:\n%s", theirs, command, out)
			}
		}

		_, stderr, code := f.run("", "uninstall", "--yes")
		if code != 0 || !strings.Contains(stderr, note) ||
			strings.TrimSpace(f.read(grokFile)) != strings.TrimSpace(theirs) {
			t.Errorf("%q: uninstall = %d, %q, left\n%s", theirs, code, stderr, f.read(grokFile))
		}
	}
}

// TestSkillsReachGrokOnce: a skill for Grok Build and others is the one copy in
// ~/.agents/skills.
func TestSkillsReachGrokOnce(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	writeExecutable(t, f.path("bin/grok"))
	f.login()
	f.mustRun("", "skills", "add", "pdf", "--harness", "grok,codex", "--yes")

	if !f.exists(".agents/skills/pdf/SKILL.md") || f.exists(".grok/skills") || f.exists(".codex/skills") {
		t.Errorf("not one shared copy: %v", f.snapshot())
	}

	if _, stderr, code := f.run(
		"",
		"skills",
		"add",
		"--subagent",
		"greeter",
		"--harness",
		"grok",
		"--yes",
	); code == 0 ||
		!strings.Contains(stderr, "Grok Build") {
		t.Errorf("an agent for Grok Build = %d, %q", code, stderr)
	}
}

// TestGrokSecondHepm: Grok Build loads Claude Code's servers beside its own. One
// that has the plugin's name takes its place, so it is no second one, and
// neither are Claude Code's once the person turned those off in Grok.
func TestGrokSecondHepm(t *testing.T) {
	t.Parallel()

	const (
		address = `https://gw.mcp.qa.hep.dev/`
		claude  = `{"mcpServers":{"theirs":{"url":"` + address + `"},"hepm-qa":{"url":"` + address + `"}}}`
		own     = "[mcp_servers.mine]\nurl = \"" + address + "\"\n\n[mcp_servers.hepm-qa]\nurl = \"" + address + "\"\n"
		also    = "hep: hepos MCP Gateway is also in ~/"
	)

	for name, c := range map[string]struct {
		config string
		want   []string
	}{
		"both read":         {own, []string{grokFile + " as mine,", ".claude.json as theirs,"}},
		"Claude Code's off": {own + "\n[compat.claude]\nmcps = false\n", []string{grokFile + " as mine,"}},
		"Claude Code's own": {"", []string{".claude.json as theirs,"}},
	} {
		f := newFixture(t)
		writeExecutable(t, f.path("bin/grok"))
		f.write(".claude.json", claude)

		if c.config != "" {
			f.write(grokFile, c.config)
		}

		_, stderr, code := f.run("", "install", "--harness", "grok", "--yes")
		if code != 0 || strings.Count(stderr, also) != len(c.want) {
			t.Errorf("%s: install = %d, %q", name, code, stderr)
		}

		for _, want := range c.want {
			if !strings.Contains(stderr, also+want) {
				t.Errorf("%s: no %q in %q", name, want, stderr)
			}
		}

		if f.read(".claude.json") != claude {
			t.Errorf("%s: hep changed Claude Code's servers", name)
		}
	}
}
