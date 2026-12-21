package cli_test

import (
	"slices"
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
	f.mustRun("", "install", "gateway", "--harness", "copilot", "--yes")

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

	refresh := []string{"install", "gateway", "--harness", "copilot", "--models-only"}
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

	f.mustRun("", "uninstall", "gateway", "--harness", "copilot", "--yes")

	if got := f.read(copilotFile); got != existing {
		t.Errorf("uninstall left %s", got)
	}
}

// TestCopilotSignedOut: without a sign-in the install writes no models, and
// says how to list them; a later install keeps the ones it has.
func TestCopilotSignedOut(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, stderr, code := f.run("", "install", "gateway", "--harness", "copilot", "--yes")
	if code != 0 ||
		!strings.Contains(stderr, "--harness copilot --env qa --models-only` sets up GitHub Copilot CLI's models") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if types, models := f.copilotConfig(copilotFile); len(types) != 2 || len(models) != 0 {
		t.Errorf("signed out: %v, %v", types, models)
	}

	f.login()
	f.mustRun("", "install", "gateway", "--harness", "copilot", "--models-only")
	f.mustRun("", "logout")
	f.run("", "install", "gateway", "--harness", "copilot", "--yes")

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
	f.mustRun("", "install", "gateway", "--harness", "copilot", "--yes")

	if types, models := f.copilotConfig(
		"cop/providers.json",
	); len(types) != 3 || len(models) != 3 ||
		f.exists(copilotFile) {
		t.Errorf("providers = %v, models = %v", types, models)
	}

	f.mustRun("", "uninstall", "gateway", "--harness", "copilot", "--yes")

	if got := f.read("cop/providers.json"); got != existing {
		t.Errorf("uninstall left %s", got)
	}
}

// TestCopilotRefusesUnsafeFile leaves a file hep cannot edit as it was.
func TestCopilotRefusesUnsafeFile(t *testing.T) {
	t.Parallel()

	for _, body := range []string{
		`{"providers": {}}`, `[]`, `{"providers": [`, "{\"providers\": [\n// mine\n{\"name\": \"a\"}]}",
	} {
		f := newFixture(t)
		f.write(copilotFile, body)
		f.login()

		if _, stderr, code := f.run("", "install", "gateway", "--harness", "copilot", "--yes"); code == 0 ||
			f.read(copilotFile) != body {
			t.Errorf("%s: install = %d, %q; left %s", body, code, stderr, f.read(copilotFile))
		}
	}
}

// TestRegistryCopilotAndCursor: Copilot CLI takes agents and skills, Cursor
// CLI skills only; Copilot CLI no skills where it would not read them.
func TestRegistryCopilotAndCursor(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	writeExecutable(t, f.path("bin/cursor-agent"))

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "greeter", "--skill", "pdf",
		"--harness", "copilot,cursor"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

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

	if _, stderr, code := f.run("", "uninstall", "registry", "--yes"); code != 0 ||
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

// TestPluginServedHarnesses: these harnesses get hepm without hep's install,
// and Cursor CLI, Hermes and OpenClaw no Gateway install.
func TestPluginServedHarnesses(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	for _, name := range []string{"cursor-agent", "hermes", "openclaw"} {
		writeExecutable(t, f.path("bin/"+name))
	}

	before := f.snapshot()

	for id, note := range map[string]string{
		"copilot": "from the hepos plugin", "cursor": "from the hepos plugin",
		"hermes": "with its own command and sign-in", "openclaw": "with its own command and sign-in",
	} {
		_, stderr, code := f.run("", "install", "hepm", "--harness", id, "--yes")
		if code != 0 || !strings.Contains(stderr, note) {
			t.Errorf("install hepm --harness %s = %d, %q", id, code, stderr)
		}
	}

	for id, note := range map[string]string{
		"cursor": "only its own models", "hermes": "from the hepos plugin", "openclaw": "from the hepos plugin",
	} {
		_, stderr, code := f.run("", "install", "gateway", "--harness", id, "--yes")
		if code != int(exit.Blocked) || !strings.Contains(stderr, note) {
			t.Errorf("install gateway --harness %s = %d, %q", id, code, stderr)
		}
	}

	assertSame(t, before, f.snapshot(), "a refused install")

	if !slices.Contains(strings.Fields(f.mustRun("", "install", "gateway", "--help")), "openclaw);") {
		t.Error("--help does not list the harnesses")
	}
}
