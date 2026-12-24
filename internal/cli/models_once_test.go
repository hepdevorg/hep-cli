package cli_test

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/pelletier/go-toml/v2"
	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// The two views of the Gateway's model listing. The whole one names a model by
// its slug and once more by each of its rows.
const (
	wholeListing = `{"data":[
 {"id":"anthropic/claude-opus-5.5","model_slug":"claude-opus-5.5","owned_by":"anthropic","supported_endpoint_types":["anthropic"]},
 {"id":"anthropic/claude-sonnet-5","model_slug":"claude-sonnet-5","owned_by":"anthropic","supported_endpoint_types":["anthropic"]},
 {"id":"openai/gpt-5.5","model_slug":"gpt-5.5","owned_by":"openai","supported_endpoint_types":["openai"]},
 {"id":"claude-opus-5.5","display_name":"Claude Opus 5.5","members":["anthropic/claude-opus-5.5"]},
 {"id":"claude-sonnet-5","display_name":"Claude Sonnet 5","members":["anthropic/claude-sonnet-5"]},
 {"id":"gpt-5.5","display_name":"GPT-5.5","members":["openai/gpt-5.5"]}]}`
	harnessListing = `{"data":[
 {"id":"claude-opus-5.5","display_name":"Claude Opus 5.5","owned_by":"anthropic","supported_endpoint_types":["anthropic"]},
 {"id":"claude-sonnet-5","display_name":"Claude Sonnet 5","owned_by":"anthropic","supported_endpoint_types":["anthropic"]},
 {"id":"gpt-5.5","display_name":"GPT-5.5","owned_by":"openai","supported_endpoint_types":["openai"]}]}`
)

// servesViews makes the fixture gateway answer a listing as hepos Gateway does:
// the harness view when asked for it or when the request names its harness, else
// everything.
func (f *fixture) servesViews() {
	next := f.gateway.Config.Handler
	f.gateway.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			next.ServeHTTP(w, r)

			return
		}

		listing := wholeListing

		switch view := r.URL.Query().Get("view"); {
		case view == "harness", view == "" && r.Header.Get("X-Harness-ID") != "":
			listing = harnessListing
		case view != "" && view != "all":
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		if _, err := io.WriteString(w, listing); err != nil {
			f.t.Error(err)
		}
	})
	f.codexModels = `{"models":[{"slug":"claude-opus-5.5"},{"slug":"claude-sonnet-5"},{"slug":"gpt-5.5"}]}`
}

// lists are the model IDs address answers a tool that sends headers.
func (f *fixture) lists(address string, headers map[string]string) []string {
	f.t.Helper()

	// Straight to the handler: the credential is not what this is about.
	request := httptest.NewRequestWithContext(f.t.Context(), http.MethodGet, address, nil)
	request.Header.Set("Authorization", "Bearer "+testKey)

	for name, value := range headers {
		request.Header.Set(name, value)
	}

	answer := httptest.NewRecorder()
	f.gateway.Config.Handler.ServeHTTP(answer, request)

	var list struct {
		Data   []struct{ ID string }   `json:"data"`
		Models []struct{ Slug string } `json:"models"`
	}
	if err := sonic.Unmarshal(answer.Body.Bytes(), &list); err != nil {
		f.t.Fatalf("%s: %v", address, err)
	}

	var ids []string
	for _, model := range list.Data {
		ids = append(ids, model.ID)
	}

	for _, model := range list.Models {
		ids = append(ids, model.Slug)
	}

	return ids
}

// TestEveryToolListsAModelOnce: whatever way a tool gets its models from what
// hep wrote, it shows each model of the workspace once. The harness tests
// (harness/*.test.ts) do the same for the sign-in of omp, Pi and OpenCode.
func TestEveryToolListsAModelOnce(t *testing.T) {
	t.Parallel()

	const provider = "hep-qa-infra"

	unmarshal := func(f *fixture, file string, decode func([]byte, any) error, into any) {
		f.t.Helper()

		if err := decode([]byte(f.read(file)), into); err != nil {
			f.t.Fatal(err)
		}
	}

	copilot := func(f *fixture) []string {
		_, models := f.copilotConfig(copilotFile)

		return slices.Collect(maps.Keys(models))
	}
	grok := func(f *fixture) []string {
		var ids []string
		for _, model := range f.grokConfig(grokFile).Model {
			ids = append(ids, model.Model)
		}

		return ids
	}
	claude := func(f *fixture) []string {
		settings := f.claudeUserSettings()

		var ids []string
		for _, row := range settings.ModelPicker.Options {
			ids = append(ids, row.Model)
		}

		// Claude Code's own rows are one for each alias, whatever it maps to.
		if !*settings.ModelPicker.ReplaceBuiltInOptions {
			for _, alias := range gateway.ClaudeAliases {
				ids = append(ids, settings.Env[alias.Variable])
			}
		}

		// It adds the Claude models it finds itself, unless they have a row.
		name, value, _ := strings.Cut(settings.Env["ANTHROPIC_CUSTOM_HEADERS"], ": ")
		for _, id := range f.lists(settings.Env["ANTHROPIC_BASE_URL"]+"/v1/models?limit=1000",
			map[string]string{name: value, "Anthropic-Version": "2023-06-01"}) {
			if strings.Contains(id, "claude") && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}

		return ids
	}

	for name, tool := range map[string]struct {
		harness string
		login   bool
		shown   func(f *fixture) []string
	}{
		// omp lists the models itself, with the headers of its provider.
		"omp, key": {harness: "omp", shown: func(f *fixture) []string {
			var config struct {
				Providers map[string]struct {
					Headers map[string]string `yaml:"headers"`
					BaseURL string            `yaml:"baseUrl"`
				} `yaml:"providers"`
			}

			unmarshal(f, ".omp/agent/models.yml", yaml.Unmarshal, &config)

			return f.lists(config.Providers[provider].BaseURL+"/models", config.Providers[provider].Headers)
		}},
		"Pi, key": {harness: "pi", shown: func(f *fixture) []string {
			var config struct {
				Providers map[string]struct {
					Models []struct{ ID string } `json:"models"`
				} `json:"providers"`
			}

			unmarshal(f, ".pi/agent/models.json", sonic.Unmarshal, &config)

			var ids []string
			for _, model := range config.Providers[provider].Models {
				ids = append(ids, model.ID)
			}

			return ids
		}},
		"OpenCode, key": {harness: "opencode", shown: func(f *fixture) []string {
			var config struct {
				Providers map[string]struct {
					Models map[string]any `json:"models"`
				} `json:"providers"`
			}

			unmarshal(f, ".config/opencode/opencode.json", sonic.Unmarshal, &config)

			return slices.Collect(maps.Keys(config.Providers[provider].Models))
		}},
		"Codex, key": {harness: "codex", shown: func(f *fixture) []string {
			var catalog struct {
				Models []struct{ Slug string } `json:"models"`
			}

			unmarshal(f, ".codex/hep-qa-infra.models.json", sonic.Unmarshal, &catalog)

			var ids []string
			for _, model := range catalog.Models {
				ids = append(ids, model.Slug)
			}

			return ids
		}},
		"Codex, sign-in": {harness: "codex", login: true, shown: func(f *fixture) []string {
			var config struct {
				Providers map[string]struct {
					Catalog string `toml:"model_catalog_url"`
				} `toml:"model_providers"`
			}

			unmarshal(f, ".codex/config.toml", toml.Unmarshal, &config)

			return f.lists(config.Providers[provider].Catalog+"?client_version=0.179.0", nil)
		}},
		"Claude Code, key":     {harness: "claude-code", shown: claude},
		"Claude Code, sign-in": {harness: "claude-code", login: true, shown: claude},
		"Copilot CLI, key":     {harness: "copilot", shown: copilot},
		"Copilot CLI, sign-in": {harness: "copilot", login: true, shown: copilot},
		"Grok Build, key":      {harness: "grok", shown: grok},
		"Grok Build, sign-in":  {harness: "grok", login: true, shown: grok},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			writeExecutable(t, f.path("bin/grok"))
			f.servesViews()

			args := []string{"install", "--harness", tool.harness, "--no-plugin", "--yes"}
			if tool.login {
				f.login()
				f.mustRun("", args...)
			} else {
				f.mustRun(testKey, append(args, "--auth", "key", "--key-stdin", "--opencode-key-file")...)
			}

			if got := slices.Sorted(slices.Values(tool.shown(f))); !slices.Equal(got,
				[]string{"claude-opus-5.5", "claude-sonnet-5", "gpt-5.5"}) {
				t.Errorf("shows %q", got)
			}
		})
	}
}
