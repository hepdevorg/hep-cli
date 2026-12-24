package cli_test

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const copilotFile = ".copilot/providers.json"

// copilotConfig reads a providers file: each provider's type and each
// model's provider. It fails on what stops Copilot CLI from starting: a
// provider or model defined twice, or a model without its provider.
func (f *fixture) copilotConfig(rel string) (types, models map[string]string) {
	f.t.Helper()

	var config struct {
		Providers []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"providers"`
		Models []struct {
			ID       string `json:"id"`
			Provider string `json:"provider"`
		} `json:"models"`
	}

	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(rel)), &config); err != nil {
		f.t.Fatal(err)
	}

	types, models = map[string]string{}, map[string]string{}

	for _, provider := range config.Providers {
		if _, ok := types[provider.Name]; ok {
			f.t.Fatalf("provider %s is defined twice", provider.Name)
		}

		types[provider.Name] = provider.Type
	}

	for _, model := range config.Models {
		if _, ok := models[model.ID]; ok {
			f.t.Fatalf("model %s is defined twice", model.ID)
		}

		if _, ok := types[model.Provider]; !ok {
			f.t.Fatalf("model %s has no provider %s", model.ID, model.Provider)
		}

		models[model.ID] = model.Provider
	}

	return types, models
}

// TestCopilotLogin: a login install puts each model on its own wire next to
// the person's providers, with hep's sign-in handed out per request and no
// credential in the file; a refresh changes only the models.
func TestCopilotLogin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	existing := `{"providers": [{"name": "ollama", "baseUrl": "http://127.0.0.1:11434/v1"}],` +
		` "models": [{"id": "qwen3", "provider": "ollama"}]}`
	f.write(copilotFile, existing)
	f.login()
	f.mustRun("", "install", "--harness", "copilot", "--yes")

	types, models := f.copilotConfig(copilotFile)
	if types["hep-qa-infra"] != "openai" || types["hep-qa-infra-messages"] != "anthropic" || len(types) != 3 {
		t.Errorf("providers = %v", types)
	}

	if len(models) != 4 || models["claude-opus-5.5"] != "hep-qa-infra-messages" ||
		models["gpt-5.5"] != "hep-qa-infra" || models["local/qwen"] != "hep-qa-infra" || models["qwen3"] != "ollama" {
		t.Errorf("models = %v", models)
	}

	helper := "gateway token --harness copilot --env qa --auth login --realm qa.hep.dev"

	token, _, code := f.run("", strings.Fields(helper)...)
	if code != 0 || !f.issuer.validAccess("Bearer "+token, gatewayAudience) {
		t.Fatalf("the helper printed no access token: exit %d", code)
	}

	if body := f.read(copilotFile); strings.Contains(body, token) || !strings.Contains(body, f.self+" "+helper) {
		t.Fatalf("the file holds a credential or not the helper:\n%s", body)
	}

	// Every Messages model gone: its list goes, its provider stays.
	f.models = `{"data":[{"id":"new","model_slug":null,"supported_endpoint_types":["openai"]}]}`

	refresh := []string{"gateway", "refresh", "--harness", "copilot"}
	if out := f.mustRun("", refresh...); !strings.Contains(out, "GitHub Copilot CLI's models updated (1 in /model)") {
		t.Errorf("refresh = %q", out)
	}

	types, models = f.copilotConfig(copilotFile)
	if len(types) != 3 || len(models) != 2 || models["new"] != "hep-qa-infra" || models["qwen3"] != "ollama" {
		t.Errorf("after a refresh: %v, %v", types, models)
	}

	if out := f.mustRun("", refresh...); !strings.Contains(out, "up to date") {
		t.Errorf("second refresh = %q", out)
	}

	refreshed := f.read(copilotFile)
	f.write(copilotFile, strings.Replace(refreshed, `"new"`, `"mine"`, 1))

	if _, stderr, code := f.run("", refresh...); code != int(exit.Conflict) || strings.Contains(stderr, "re-run") ||
		!strings.Contains(stderr, "run `hep install --harness copilot --env qa --force` to overwrite them") {
		t.Errorf("a refresh over a change = %d, %q", code, stderr)
	}

	f.write(copilotFile, refreshed)

	f.mustRun("", "uninstall", "--harness", "copilot", "--yes")

	if got := f.read(copilotFile); got != existing {
		t.Errorf("uninstall left %s", got)
	}
}

// TestCopilotSignedOut: without a sign-in the install writes no models, and
// says how to list them; a later install keeps the ones it has.
func TestCopilotSignedOut(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, stderr, code := f.run("", "install", "--harness", "copilot", "--yes")
	if code != 0 ||
		!strings.Contains(
			stderr,
			"hep gateway refresh --harness copilot --env qa` sets up GitHub Copilot CLI's models",
		) {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if types, models := f.copilotConfig(copilotFile); len(types) != 2 || len(models) != 0 {
		t.Errorf("signed out: %v, %v", types, models)
	}

	f.login()
	f.mustRun("", "gateway", "refresh", "--harness", "copilot")
	f.mustRun("", "logout")
	f.run("", "install", "--harness", "copilot", "--yes")

	if _, models := f.copilotConfig(copilotFile); len(models) != 3 {
		t.Errorf("signed out again: %v", models)
	}
}

// TestCopilotReplacesSameName: a provider of the person's with hep's name is
// replaced, never doubled, and comes back on uninstall.
func TestCopilotReplacesSameName(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.env = map[string]string{"COPILOT_HOME": f.path("cop")}
	existing := `{"providers": [{"name": "hep-qa-infra", "baseUrl": "https://old.example/v1"}, {"name": "b", "baseUrl": "https://b"}],` +
		` "models": [{"id": "gpt-5.5", "provider": "hep-qa-infra"}]}`
	f.write("cop/providers.json", existing)
	f.login()
	f.mustRun("", "install", "--harness", "copilot", "--yes")

	if types, models := f.copilotConfig(
		"cop/providers.json",
	); len(types) != 3 || len(models) != 3 ||
		f.exists(copilotFile) {
		t.Errorf("providers = %v, models = %v", types, models)
	}

	f.mustRun("", "uninstall", "--harness", "copilot", "--yes")

	if got := f.read("cop/providers.json"); got != existing {
		t.Errorf("uninstall left %s", got)
	}
}

// TestCopilotRefusesUnsafeFile names a file hep cannot edit and leaves it as
// it was.
func TestCopilotRefusesUnsafeFile(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]exit.Code{
		`{"providers": {}}`: exit.Blocked,
		`{"models": {}}`:    exit.Blocked,
		`[]`:                exit.Blocked,
		"{\"providers\": [\n// mine\n{\"name\": \"a\"}]}": exit.Blocked,
		// Not a file of an unsupported layout: it is broken.
		`{"providers": [`: exit.Failure,
	} {
		f := newFixture(t)
		f.write(copilotFile, body)
		f.login()

		if _, stderr, code := f.run("", "install", "--harness", "copilot", "--yes"); code != int(want) ||
			!strings.Contains(stderr, copilotFile) || f.read(copilotFile) != body {
			t.Errorf("%s: install = %d, want %d, %q; left %s", body, code, want, stderr, f.read(copilotFile))
		}
	}
}

// TestCopilotProvidersConfig: hep writes the file COPILOT_PROVIDERS_CONFIG
// names, also with a COPILOT_HOME, and restores it.
func TestCopilotProvidersConfig(t *testing.T) {
	t.Parallel()

	const file, existing = "config/copilot.json", `{"providers": [{"name": "b", "baseUrl": "https://b"}]}`

	f := newFixture(t)
	f.env = map[string]string{"COPILOT_HOME": f.path("cop"), "COPILOT_PROVIDERS_CONFIG": f.path(file)}
	f.write(file, existing)
	f.login()
	f.mustRun("", "install", "--harness", "copilot", "--yes")

	if types, models := f.copilotConfig(file); len(types) != 3 || len(models) != 3 || f.exists(copilotFile) ||
		f.exists("cop/providers.json") {
		t.Errorf("providers = %v, models = %v", types, models)
	}

	f.mustRun("", "gateway", "refresh", "--harness", "copilot")
	f.mustRun("", "uninstall", "--harness", "copilot", "--yes")

	if got := f.read(file); got != existing {
		t.Errorf("uninstall left %s", got)
	}
}

// TestRefreshInAnotherConfiguration: a refresh in an environment that selects
// another configuration than the install's refuses and touches no file: its
// models would go where their provider is not.
func TestRefreshInAnotherConfiguration(t *testing.T) {
	t.Parallel()

	const theirs = `{"providers": [{"name": "b", "baseUrl": "https://b"}], "models": [{"id": "m", "provider": "b"}]}`

	for _, tc := range []struct{ variable, value, harness, installed string }{
		{"COPILOT_HOME", "other", "copilot", "~/" + copilotFile},
		{"COPILOT_PROVIDERS_CONFIG", "other/providers.json", "copilot", "~/" + copilotFile},
		{"CLAUDE_CONFIG_DIR", "other", "claude-code", "~/.claude/settings.json"},
		{"GROK_HOME", "other", "grok", "~/" + grokFile},
	} {
		t.Run(tc.variable, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			writeExecutable(t, f.path("bin/grok"))
			f.write("other/providers.json", theirs)
			f.login()
			f.mustRun("", "install", "--harness", tc.harness, "--yes")
			f.models = `{"data":[{"id":"new","model_slug":null,"supported_endpoint_types":["openai"]}]}`

			before := f.snapshot()
			refresh := []string{"gateway", "refresh", "--harness", tc.harness}
			f.env = map[string]string{tc.variable: f.path(tc.value)}

			if _, stderr, code := f.run("", refresh...); code != int(exit.Blocked) ||
				!strings.Contains(stderr, tc.installed) ||
				!strings.Contains(stderr, "hep install --harness "+tc.harness+" --env qa") {
				t.Errorf("refresh = %d, %q", code, stderr)
			}

			assertSame(t, before, f.snapshot(), "a refused refresh")

			f.env = nil
			if out := f.mustRun("", refresh...); !strings.Contains(out, "models updated") {
				t.Errorf("refresh of the installed configuration = %q", out)
			}
		})
	}
}

// TestCopilotMovesSignedOut: an install into another file, signed out, leaves
// neither file with models but no provider.
func TestCopilotMovesSignedOut(t *testing.T) {
	t.Parallel()

	const theirs = `{"providers": [{"name": "b", "baseUrl": "https://b"}], "models": [{"id": "m", "provider": "b"}]}`

	f := newFixture(t)
	f.write(copilotFile, theirs)
	f.login()
	f.mustRun("", "install", "--harness", "copilot", "--yes")
	f.mustRun("", "logout")

	f.env = map[string]string{"COPILOT_HOME": f.path("other")}
	if _, stderr, code := f.run("", "install", "--harness", "copilot", "--yes"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if got := f.read(copilotFile); got != theirs {
		t.Errorf("the file hep left holds %s", got)
	}

	if types, models := f.copilotConfig("other/providers.json"); len(types) != 2 || len(models) != 0 {
		t.Errorf("the new file: %v, %v", types, models)
	}
}

// TestRegistryCopilotAndCursor: Copilot CLI takes agents and skills, Cursor
// CLI skills only; Copilot CLI no skills where it would not read them.
func TestRegistryCopilotAndCursor(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	writeExecutable(t, f.path("bin/cursor-agent"))

	f.mustAdd(testKey, "--auth", "key", "--key-stdin", "--yes", "--agent", "greeter", "--harness", "copilot")
	f.mustAdd("", "--auth", "key", "--yes", "--skill", "pdf", "--harness", "copilot,cursor")

	if !f.exists(".copilot/agents/greeter.agent.md") || !f.exists(".agents/skills/pdf") {
		t.Errorf("tools ran %q", f.toolRuns())
	}

	installed := map[string]int{}
	for _, p := range f.registryPackages() {
		installed[p.Harness]++
	}

	if installed["copilot"] != 2 || installed["cursor"] != 1 {
		t.Errorf("recorded %v", installed)
	}

	if _, stderr, code := f.run("", "uninstall", "--yes"); code != 0 ||
		f.exists(".copilot/agents/greeter.agent.md") || f.exists(".agents/skills/pdf") {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	if _, stderr, code := f.installRegistryKey("", "--yes", "--agent", "greeter",
		"--harness", "cursor"); code != int(exit.Blocked) {
		t.Errorf("an agent for Cursor CLI = %d, %q", code, stderr)
	}

	f.env["COPILOT_HOME"] = f.path("cop")

	if _, stderr, code := f.installRegistryKey("", "--yes", "--skill", "pdf",
		"--harness", "copilot"); code != int(exit.Blocked) || !strings.Contains(stderr, "COPILOT_HOME") {
		t.Errorf("a skill with COPILOT_HOME = %d, %q", code, stderr)
	}
}

// TestInstallRefusesWhatInstallsItself: Cursor CLI, Hermes and OpenClaw install
// the plugin themselves, whether they are here or not.
func TestInstallRefusesWhatInstallsItself(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	writeExecutable(t, f.path("bin/cursor-agent"))

	before := f.snapshot()

	for id, name := range map[string]string{"cursor": "Cursor CLI", "hermes": "Hermes Agent", "openclaw": "OpenClaw"} {
		stdout, stderr, code := f.run("", "install", "--harness", id, "--yes")
		if code != int(exit.Blocked) || stdout != "" || !strings.Contains(stderr,
			name+": install the hepos plugin yourself: https://github.com/hepdevorg/hep-plugins#install") {
			t.Errorf("install --harness %s = %d, %q, %q", id, code, stdout, stderr)
		}
	}

	assertSame(t, before, f.snapshot(), "a refused install")
}
