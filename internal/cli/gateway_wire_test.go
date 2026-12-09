package cli_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// wireModels is a harness view with per-model wires and metadata: a Claude
// model billed to the person's subscription on Messages, an OpenAI model
// preferring Responses, an OpenRouter-served Claude model preferring
// Responses over Messages (the gateway's order wins), and a Chat-only model.
const wireModels = `{"data":[
 {"id":"claude-opus-5.5","display_name":"Claude Opus 5.5","members":["anthropic/claude-opus-5.5"]},
 {"id":"anthropic/claude-opus-5.5","model_slug":"claude-opus-5.5","owned_by":"anthropic",
  "native_model_id":"claude-opus-5-5","context_length":1000000,"max_output_tokens":128000,
  "input_modalities":["text","image","file"],"thinking_types":["adaptive","disabled"],
  "supported_endpoint_types":["anthropic","openai"],"supported_reasoning_levels":["none","low","high","max"],
  "hep_credential":{"billing":"provider_subscription"}},
 {"id":"gpt-5.5","display_name":"GPT-5.5","members":["openai/gpt-5.5"]},
 {"id":"openai/gpt-5.5","model_slug":"gpt-5.5","owned_by":"openai","native_model_id":"gpt-5.5",
  "context_length":272000,"max_output_tokens":128000,"input_modalities":["text","image"],
  "supported_endpoint_types":["openai-responses","openai"],"supported_reasoning_levels":["low","medium","high","xhigh"],
  "hep_credential":{"billing":"provider_subscription"}},
 {"id":"or/claude-sonnet-5","model_slug":null,"owned_by":"anthropic","native_model_id":"claude-sonnet-5",
  "supported_endpoint_types":["openai-responses","anthropic"],"hep_credential":{"billing":"hepos_credits"}},
 {"id":"local/qwen","model_slug":null,"name":"Qwen","context_length":32000,"supported_endpoint_types":["openai"]}
]}`

// TestGatewayInstallPerModelWire: each harness that speaks every wire uses a
// model's preferred one (the first endpoint type the gateway lists), with
// the gateway's output limit, input modalities and thinking levels.
func TestGatewayInstallPerModelWire(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = wireModels
	f.mustRun(testKey, "install", "gateway", "--auth", "key", "--yes", "--key-stdin", "--opencode-key-file",
		"--harness", "omp,pi,opencode")

	var omp struct {
		Providers map[string]struct {
			ModelOverrides map[string]map[string]string `yaml:"modelOverrides"`
		} `yaml:"providers"`
	}
	if err := yaml.Unmarshal([]byte(f.read(".omp/agent/models.yml")), &omp); err != nil {
		t.Fatal(err)
	}

	wantOMP := map[string]map[string]string{
		"claude-opus-5.5":    {"api": "anthropic-messages"},
		"gpt-5.5":            {"api": "openai-responses"},
		"or/claude-sonnet-5": {"api": "openai-responses"},
	}
	if got := omp.Providers["hep-qa"].ModelOverrides; !reflect.DeepEqual(got, wantOMP) {
		t.Errorf("omp modelOverrides = %v, want %v", got, wantOMP)
	}

	type piModel struct {
		ThinkingLevelMap map[string]*string `json:"thinkingLevelMap"`
		API              string             `json:"api"`
		BaseURL          string             `json:"baseUrl"`
		ID               string             `json:"id"`
		Input            []string           `json:"input"`
		MaxTokens        int64              `json:"maxTokens"`
	}

	var pi struct {
		Providers map[string]struct {
			Models []piModel `json:"models"`
		} `json:"providers"`
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(".pi/agent/models.json")), &pi); err != nil {
		t.Fatal(err)
	}

	piModels := map[string]piModel{}
	for _, model := range pi.Providers["hep-qa"].Models {
		piModels[model.ID] = model
	}

	opus, gpt := piModels["claude-opus-5.5"], piModels["gpt-5.5"]
	if opus.API != "anthropic-messages" || opus.BaseURL != f.gateway.URL || opus.MaxTokens != 128000 ||
		!reflect.DeepEqual(opus.Input, []string{"text", "image"}) {
		t.Errorf("pi opus = %+v", opus)
	}

	if level, ok := opus.ThinkingLevelMap["max"]; !ok || level == nil || *level != "max" {
		t.Errorf("pi opus thinkingLevelMap = %v, want max listed", opus.ThinkingLevelMap)
	}

	if level, ok := opus.ThinkingLevelMap["medium"]; !ok || level != nil {
		t.Errorf("pi opus medium = %v, want unsupported (null)", level)
	}

	if _, ok := opus.ThinkingLevelMap["off"]; ok {
		t.Errorf("pi opus can turn thinking off, got %v", opus.ThinkingLevelMap)
	}

	if gpt.API != "openai-responses" || gpt.BaseURL != "" {
		t.Errorf("pi gpt-5.5 = %+v, want Responses on the provider base URL", gpt)
	}

	if level, ok := gpt.ThinkingLevelMap["off"]; !ok || level != nil {
		t.Errorf("pi gpt-5.5 off = %v, want unsupported (null)", gpt.ThinkingLevelMap)
	}

	if qwen := piModels["local/qwen"]; qwen.API != "" || qwen.ThinkingLevelMap != nil || qwen.Input != nil {
		t.Errorf("pi qwen = %+v, want the provider's Chat and defaults", qwen)
	}

	type openCodeModel struct {
		Capabilities *struct {
			Reasoning *struct {
				Effort    []string `json:"effort"`
				Supported bool     `json:"supported"`
				Toggle    bool     `json:"toggle"`
			} `json:"reasoning"`
			Input []string `json:"input"`
		} `json:"capabilities"`
		Package string `json:"package"`
		Limit   struct {
			Output int64 `json:"output"`
		} `json:"limit"`
	}

	var openCode struct {
		Providers map[string]struct {
			Models map[string]openCodeModel `json:"models"`
		} `json:"providers"`
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(".config/opencode/opencode.json")), &openCode); err != nil {
		t.Fatal(err)
	}

	models := openCode.Providers["hep-qa"].Models

	packages := map[string]string{}
	for id, model := range models {
		packages[id] = model.Package
	}

	wantPackages := map[string]string{
		"claude-opus-5.5":    "@opencode/ai/providers/anthropic-compatible",
		"gpt-5.5":            "@opencode/ai/providers/openai",
		"or/claude-sonnet-5": "@opencode/ai/providers/openai-compatible-responses",
		"local/qwen":         "",
	}
	if !reflect.DeepEqual(packages, wantPackages) {
		t.Errorf("opencode packages = %v, want %v", packages, wantPackages)
	}

	ocOpus := models["claude-opus-5.5"]
	if ocOpus.Limit.Output != 128000 || ocOpus.Capabilities == nil || ocOpus.Capabilities.Reasoning == nil ||
		!ocOpus.Capabilities.Reasoning.Supported || !ocOpus.Capabilities.Reasoning.Toggle ||
		!reflect.DeepEqual(ocOpus.Capabilities.Reasoning.Effort, []string{"low", "high", "max"}) ||
		!reflect.DeepEqual(ocOpus.Capabilities.Input, []string{"text", "image", "pdf"}) {
		t.Errorf("opencode opus = %+v", ocOpus)
	}

	if qwen := models["local/qwen"]; qwen.Limit.Output != 16384 || qwen.Capabilities != nil {
		t.Errorf("opencode qwen = %+v, want the fallback output limit and no capabilities", qwen)
	}
}

// TestGatewayInstallClaudeOverrides: Claude Code treats each gateway ID as
// the Anthropic model it serves (modelOverrides) and caches prompts for an
// hour only when Claude models bill to the person's own subscription.
func TestGatewayInstallClaudeOverrides(t *testing.T) {
	t.Parallel()

	type settings struct {
		ModelOverrides map[string]string `json:"modelOverrides"`
		Env            map[string]string `json:"env"`
	}

	read := func(f *fixture) settings {
		var s settings
		if err := sonic.ConfigStd.Unmarshal([]byte(f.read(".claude/settings.json")), &s); err != nil {
			t.Fatal(err)
		}

		return s
	}

	f := newFixture(t)
	f.models = wireModels
	f.mustRun(testKey, "install", "gateway", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	got := read(f)

	want := map[string]string{"claude-opus-5-5": "claude-opus-5.5", "claude-sonnet-5": "or/claude-sonnet-5"}
	if !reflect.DeepEqual(got.ModelOverrides, want) {
		t.Errorf("modelOverrides = %v, want %v", got.ModelOverrides, want)
	}

	if got.Env["ENABLE_PROMPT_CACHING_1H"] != "1" {
		t.Errorf("env = %v, want ENABLE_PROMPT_CACHING_1H=1 for a subscription-billed Claude model", got.Env)
	}

	g := newFixture(t)
	g.mustRun(testKey, "install", "gateway", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	if got = read(g); got.ModelOverrides != nil || got.Env["ENABLE_PROMPT_CACHING_1H"] != "" {
		t.Errorf("settings without native IDs or a subscription = %+v", got)
	}
}

// TestGatewayOldPiNamesPackage: the previous Pi distribution installs the
// same `pi` binary, so the version error names the package hep supports.
func TestGatewayOldPiNamesPackage(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.piVersion = "0.73.1"

	_, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--yes", "--key-stdin", "--harness", "pi")
	if code != int(exit.Blocked) ||
		!strings.Contains(stderr, "Pi 0.73.1 is too old; hep needs 1.5.2 or later (@earendil-works/pi-coding-agent)") {
		t.Fatalf("install with an old Pi = %d, %q", code, stderr)
	}
}
