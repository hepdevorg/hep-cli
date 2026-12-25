package cli_test

import (
	"os"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const grokFile = ".grok/config.toml"

type grokConfig struct {
	Auth map[string]struct {
		Command string   `toml:"command"`
		Args    []string `toml:"args"`
		TTL     int      `toml:"token_ttl_secs"`
	} `toml:"auth_provider"`
	Providers map[string]struct {
		Headers map[string]string `toml:"extra_headers"`
		BaseURL string            `toml:"base_url"`
		Auth    string            `toml:"auth_provider"`
	} `toml:"model_providers"`
	Model map[string]struct {
		Model    string `toml:"model"`
		Provider string `toml:"model_provider"`
		Backend  string `toml:"api_backend"`
		Efforts  []struct {
			Value   string `toml:"value"`
			Default bool   `toml:"default"`
		} `toml:"reasoning_efforts"`
	} `toml:"model"`
	Models map[string]string `toml:"models"`
}

// grokConfig reads Grok Build's configuration, in whatever layout. Each model
// needs its provider, and that its credential command.
func (f *fixture) grokConfig(rel string) grokConfig {
	f.t.Helper()

	var config grokConfig
	if err := toml.Unmarshal([]byte(f.read(rel)), &config); err != nil {
		f.t.Fatal(err)
	}

	for id, model := range config.Model {
		provider, ok := config.Providers[model.Provider]
		if _, auth := config.Auth[provider.Auth]; model.Provider != "" && (!ok || !auth) {
			f.t.Fatalf("model %s has no provider %s, or that no command", id, model.Provider)
		}
	}

	return config
}

// TestGrokLogin: a login install puts each model on its own wire next to the
// person's, with hep's sign-in handed out by a command and no credential in the
// file. Grok then writes the file anew, to save a choice of /model: hep still finds its own
// values, refreshes only the models, and takes all of it back.
func TestGrokLogin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	writeExecutable(t, f.path("bin/grok"))
	f.write(grokFile, "[model.mine]\nmodel = \"m\"\n")
	f.models = `{"data":[` +
		`{"id":"claude-opus-5.5","supported_endpoint_types":["anthropic"],"supported_reasoning_levels":["low","turbo","high"],"default_reasoning_level":"high"},` +
		`{"id":"gpt-5.5","supported_endpoint_types":["openai"],"supported_reasoning_levels":["low","medium","high"]},` +
		`{"id":"plain","supported_endpoint_types":["openai"],"supported_reasoning_levels":["none","high"]}]}`
	f.login()

	if out := f.mustRun("", "install", "--harness", "grok", "--yes"); !strings.Contains(out, "Grok Build  installed") {
		t.Errorf("install = %q", out)
	}

	f.grokWrites(func(config map[string]any) { config["models"] = map[string]any{"default": "mine"} })

	body := f.read(grokFile)
	if !strings.Contains(body, "[[model.'hep-qa-infra/claude-opus-5.5'.reasoning_efforts]]") {
		t.Fatalf("the fake Grok kept hep's layout:\n%s", body)
	}

	config := f.grokConfig(grokFile)
	auth, provider := config.Auth["hep-qa-infra"], config.Providers["hep-qa-infra"]
	claude, gpt := config.Model["hep-qa-infra/claude-opus-5.5"], config.Model["hep-qa-infra/gpt-5.5"]

	if auth.Command != f.self || auth.TTL != 600 || provider.Headers["X-Harness-ID"] != "grok" ||
		provider.BaseURL != f.gateway.URL+"/v1" || len(config.Model) != 4 || claude.Backend != "messages" ||
		gpt.Backend != "chat_completions" || gpt.Model != "gpt-5.5" {
		t.Errorf("configuration = %+v", config)
	}

	// Grok drops all levels for one it does not know.
	if len(claude.Efforts) != 2 || claude.Efforts[0].Value != "low" || claude.Efforts[1].Value != "high" ||
		!claude.Efforts[1].Default || claude.Efforts[0].Default || len(gpt.Efforts) != 3 || !gpt.Efforts[1].Default {
		t.Errorf("levels = %+v, %+v", claude.Efforts, gpt.Efforts)
	}

	if plain := config.Model["hep-qa-infra/plain"].Efforts; len(plain) != 2 || !plain[1].Default {
		t.Errorf("a model without a default level starts without reasoning: %+v", plain)
	}

	token, _, code := f.run("", auth.Args...)
	if code != 0 || !f.issuer.validAccess("Bearer "+token, gatewayAudience) || strings.Contains(body, token) {
		t.Fatalf("the command %q printed no access token, or the file has it: exit %d", auth.Args, code)
	}

	// In another layout, nothing is changed.
	if out := f.mustRun("", "install", "--harness", "grok", "--yes"); !strings.Contains(out, "already up to date") {
		t.Errorf("second install = %q", out)
	}

	if got := f.read(grokFile); got != body {
		t.Errorf("a second install changed the file:\n%s", got)
	}

	f.models = `{"data":[{"id":"new","supported_endpoint_types":["openai"]}]}`
	refresh := []string{"gateway", "refresh", "--harness", "grok"}

	if out := f.mustRun("", refresh...); !strings.Contains(out, "Grok Build's models updated (1 in /model)") {
		t.Errorf("refresh = %q", out)
	}

	config = f.grokConfig(grokFile)
	if len(config.Model) != 2 || config.Model["hep-qa-infra/new"].Model != "new" || config.Model["mine"].Model != "m" {
		t.Errorf("after a refresh: %+v", config.Model)
	}

	if out := f.mustRun("", refresh...); !strings.Contains(out, "up to date") {
		t.Errorf("second refresh = %q", out)
	}

	refreshed := f.read(grokFile)
	f.write(grokFile, strings.Replace(refreshed, `model = "new"`, `model = "other"`, 1))

	if _, stderr, code := f.run("", refresh...); code != int(exit.Conflict) ||
		!strings.Contains(stderr, "run `hep install --harness grok --env qa --force` to overwrite them") {
		t.Errorf("a refresh over a change = %d, %q", code, stderr)
	}

	f.write(grokFile, refreshed)
	*f.ran = nil
	f.mustRun("", "uninstall", "--harness", "grok", "--yes")

	if config = f.grokConfig(grokFile); len(config.Auth)+len(config.Providers) != 0 || len(config.Model) != 1 {
		t.Errorf("uninstall left %+v", config)
	}

	if f.exists(".grok/installed-plugins/registry.json") || f.ranMatching("marketplace") {
		t.Errorf("the plugin is still there, or hep touched Claude Code's marketplaces: %q", *f.ran)
	}
}

// TestGrokKeepsTheFile: until Grok writes the file itself, hep's tables come and
// go around the person's own text.
func TestGrokKeepsTheFile(t *testing.T) {
	t.Parallel()

	const theirs = "# mine\n[models]\ndefault = \"mine\" # yes\n\n[model.mine]\nmodel = \"m\"\n"

	f := newFixture(t)
	writeExecutable(t, f.path("bin/grok"))
	f.write(grokFile, theirs)
	f.mustRun(testKey, "install", "--harness", "grok", "--no-plugin", "--auth", "key", "--key-stdin", "--yes")

	if got := f.read(grokFile); !strings.HasPrefix(got, theirs+"\n[auth_provider.hep-qa-infra]\n") ||
		strings.Contains(got, testKey) {
		t.Errorf("install wrote %s", got)
	}

	auth := f.grokConfig(grokFile).Auth["hep-qa-infra"]
	if out := f.mustRun("", auth.Args...); out != testKey {
		t.Errorf("%q printed %q", auth.Args, out)
	}

	f.mustRun("", "uninstall", "--harness", "grok", "--yes")

	if got := f.read(grokFile); got != theirs {
		t.Errorf("uninstall left %s", got)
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
		for _, models := range []bool{false, true} {
			f := newFixture(t)
			writeExecutable(t, f.path("bin/grok"))

			if theirs != "" {
				f.write(grokFile, theirs)
			}

			if models {
				f.login()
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

		if c.own != "" {
			f.write(grokFile, "[model.\""+c.own+"\"]\nmodel = \"m\"\n")
		}

		f.login()
		f.mustRun("", "install", "--harness", "grok", "--yes")
		f.write(grokFile, f.read(grokFile)+"\n[models]\ndefault = \""+c.saved+"\"\nweb_search = \"x\"\n")

		if diff := f.mustRun("", "uninstall", "--harness", "grok", "--dry-run", "--yes"); !c.stays &&
			!strings.Contains(diff, c.saved) {
			t.Errorf("%s: a dry run does not show it:\n%s", name, diff)
		}

		f.mustRun("", "uninstall", "--harness", "grok", "--yes")

		models := f.grokConfig(grokFile).Models
		if _, stays := models["default"]; stays != c.stays || models["web_search"] != "x" {
			t.Errorf("%s: uninstall left %v", name, models)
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
		f.login()
		f.mustRun("", "install", "--harness", "grok", "--no-plugin", "--yes")
		f.write(grokFile, theirs+f.read(grokFile))

		const note = "still names one of the hepos models hep takes out as Grok Build's default"

		if out := f.mustRun("", "uninstall", "--yes", "--dry-run"); !strings.Contains(out, note) {
			t.Errorf("%q: the dry run does not say it:\n%s", theirs, out)
		}

		_, stderr, code := f.run("", "uninstall", "--yes")
		if code != 0 || !strings.Contains(stderr, note) ||
			strings.TrimSpace(f.read(grokFile)) != strings.TrimSpace(theirs) {
			t.Errorf("%q: uninstall = %d, %q, left\n%s", theirs, code, stderr, f.read(grokFile))
		}
	}
}

// TestGrokSignedOut: without a sign-in the install writes no models and says how
// to list them; a later install keeps the ones it has.
func TestGrokSignedOut(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	writeExecutable(t, f.path("bin/grok"))

	_, stderr, code := f.run("", "install", "--harness", "grok", "--yes")
	if code != 0 ||
		!strings.Contains(stderr, "hep gateway refresh --harness grok --env qa` sets up Grok Build's models") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	f.login()
	f.mustRun("", "gateway", "refresh", "--harness", "grok")
	f.mustRun("", "logout")
	f.run("", "install", "--harness", "grok", "--yes")

	if config := f.grokConfig(grokFile); len(config.Model) != 3 {
		t.Errorf("signed out again: %+v", config.Model)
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

	if _, stderr, code := f.run("", "subagent", "add", "greeter", "--harness", "grok", "--yes"); code == 0 ||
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
