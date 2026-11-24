package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// Auth modes of an install.
const (
	// AuthKey: the harness gets a hep-v1- key through `hep gateway token`
	// (milestone M0).
	AuthKey = "key"
	// AuthLogin: the harness signs in itself (milestone M1).
	AuthLogin = "login"
)

// Scopes of a Claude Code install.
const (
	ScopeUser    = "user"
	ScopeProject = "project"
)

// PlanInput is what a harness needs to describe its configuration.
type PlanInput struct {
	Source config.Source
	// HepCommand runs hep from a shell (a harness's key helper); HepPath is
	// the same program for harnesses that exec it without a shell.
	HepCommand string
	HepPath    string
	Home       string
	// Cwd is the project root for --scope project.
	Cwd string
	// CredentialsDir is hep's private credential directory (OpenCode's key
	// file lives there).
	CredentialsDir string
	Profile        Profile
	Auth           string
	Scope          string
	Models         []Model
	// Key is the gateway key; only OpenCode, which cannot run a helper,
	// writes it (into a private file, never into its configuration).
	Key         []byte
	MakeDefault bool
	// CodexInstructions are the base instructions of the installed Codex's
	// own bundled model catalog, which every gateway model row reuses.
	CodexInstructions string
}

// Harness is one coding harness hep can install into.
type Harness struct {
	Plan func(in PlanInput) ([]Item, error)
	// ID is the --harness value and the X-Harness-ID header.
	ID      string
	Name    string
	Binary  string
	Aliases []string
	// Note is shown next to the harness in the multi-select.
	Note string
	// MinKey and MinLogin are the lowest versions that support each mode.
	MinKey   Version
	MinLogin Version
}

// Harnesses lists every harness hep supports, in picker order.
func Harnesses() []Harness {
	return []Harness{
		{
			ID: "omp", Name: "omp", Binary: "omp",
			MinKey: Version{19, 0, 0}, MinLogin: Version{19, 0, 0},
			Plan: planOMP,
		},
		{
			ID: "claude-code", Name: "Claude Code", Binary: "claude", Aliases: []string{"claude"},
			Note:   "hepos replaces your claude.ai login for every session in this scope",
			MinKey: Version{2, 1, 257}, MinLogin: Version{2, 1, 257},
			Plan: planClaude,
		},
		{
			ID: "codex", Name: "Codex", Binary: "codex",
			MinKey: Version{0, 164, 0}, MinLogin: Version{0, 166, 0},
			Plan: planCodex,
		},
		{
			ID: "opencode", Name: "OpenCode", Binary: "opencode",
			MinKey: Version{2, 1, 0}, MinLogin: Version{2, 1, 0},
			Plan: planOpenCode,
		},
		{
			ID: "pi", Name: "Pi", Binary: "pi",
			MinKey: Version{1, 5, 2}, MinLogin: Version{1, 5, 2},
			Plan: planPi,
		},
	}
}

// LookupHarness finds a harness by ID or alias.
func LookupHarness(name string) (Harness, bool) {
	for _, harness := range Harnesses() {
		if harness.ID == name {
			return harness, true
		}

		for _, alias := range harness.Aliases {
			if alias == name {
				return harness, true
			}
		}
	}

	return Harness{}, false
}

// Min is the minimum version for auth.
func (h Harness) Min(auth string) Version {
	if auth == AuthLogin {
		return h.MinLogin
	}

	return h.MinKey
}

// tokenCommand is the shell command a harness runs for its key.
func tokenCommand(in PlanInput, harness string) string {
	return in.HepCommand + " gateway token --harness " + harness + " --env " + in.Profile.Name
}

func tokenArgs(in PlanInput, harness string) []string {
	return []string{"gateway", "token", "--harness", harness, "--env", in.Profile.Name}
}

func harnessHeaders(harness string) map[string]string {
	return map[string]string{"X-Harness-ID": harness}
}

func marshal(value any) ([]byte, error) {
	return sonic.ConfigStd.Marshal(value)
}

// item builds a managed value.
func item(file string, kind Kind, value any, path ...string) (Item, error) {
	body, err := marshal(value)
	if err != nil {
		return Item{}, err
	}

	return Item{File: file, Kind: kind, Path: path, Value: body, Mode: 0o600}, nil
}

func absolute(in PlanInput, value string) string {
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}

	return filepath.Join(in.Home, value)
}

// ---------------------------------------------------------------- omp

// ompAgentDir follows omp's directory rules (docs/settings.md): OMP_PROFILE,
// or PI_PROFILE without it, selects ~/.omp/profiles/<name>/agent ("default"
// or empty is the default profile); PI_CONFIG_DIR replaces `.omp` under the
// home directory; PI_CODING_AGENT_DIR replaces the default profile's agent
// directory.
func ompAgentDir(in PlanInput) string {
	profile, ok := in.Source["OMP_PROFILE"]
	if !ok {
		profile = in.Source.Get("PI_PROFILE")
	}

	if profile == "default" {
		profile = ""
	}

	if dir := in.Source.Get("PI_CODING_AGENT_DIR"); dir != "" && profile == "" {
		return absolute(in, dir)
	}

	root := ".omp"
	if dir := in.Source.Get("PI_CONFIG_DIR"); dir != "" {
		root = dir
	}

	if profile != "" {
		return filepath.Join(absolute(in, root), "profiles", profile, "agent")
	}

	return filepath.Join(absolute(in, root), "agent")
}

// ompModelsFile is models.yml, or an existing models.yaml without one.
func ompModelsFile(dir string) string {
	yml := filepath.Join(dir, "models.yml")
	yaml := filepath.Join(dir, "models.yaml")

	if _, err := os.Stat(yml); errors.Is(err, fs.ErrNotExist) {
		if _, err = os.Stat(yaml); err == nil {
			return yaml
		}
	}

	return yml
}

func planOMP(in PlanInput) ([]Item, error) {
	if in.Auth == AuthLogin {
		return nil, errLoginPending
	}

	provider := map[string]any{
		"baseUrl":   in.Profile.API(),
		"api":       "openai-completions",
		"auth":      "apiKey",
		"apiKey":    "!" + tokenCommand(in, "omp"),
		"headers":   harnessHeaders("omp"),
		"discovery": map[string]any{"type": "proxy"},
	}

	value, err := item(ompModelsFile(ompAgentDir(in)), KindYAML, provider, "providers", in.Profile.Provider)
	if err != nil {
		return nil, err
	}

	return []Item{value}, nil
}

// ---------------------------------------------------------------- Pi

func piAgentDir(in PlanInput) string {
	if dir := in.Source.Get("PI_CODING_AGENT_DIR"); dir != "" {
		return absolute(in, dir)
	}

	return filepath.Join(in.Home, ".pi", "agent")
}

type piModel struct {
	API           string `json:"api,omitempty"`
	BaseURL       string `json:"baseUrl,omitempty"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	ContextWindow int64  `json:"contextWindow,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
}

func planPi(in PlanInput) ([]Item, error) {
	if in.Auth == AuthLogin {
		return nil, errLoginPending
	}

	if len(in.Models) == 0 {
		return nil, errNoModels(in.Profile)
	}

	models := make([]piModel, 0, len(in.Models))
	for _, model := range in.Models {
		entry := piModel{
			ID: model.ID, Name: model.Name, ContextWindow: model.ContextLength,
			Reasoning: reasons(model),
		}
		// Messages-only models keep their native wire; the Anthropic SDK
		// appends /v1/messages itself.
		if messagesOnly(model) {
			entry.API, entry.BaseURL = "anthropic-messages", in.Profile.Gateway
		}

		models = append(models, entry)
	}

	provider := map[string]any{
		"baseUrl": in.Profile.API(),
		"api":     "openai-completions",
		"apiKey":  "!" + tokenCommand(in, "pi"),
		"headers": harnessHeaders("pi"),
		"models":  models,
	}

	value, err := item(
		filepath.Join(piAgentDir(in), "models.json"),
		KindJSON,
		provider,
		"providers",
		in.Profile.Provider,
	)
	if err != nil {
		return nil, err
	}

	return []Item{value}, nil
}

func messagesOnly(model Model) bool {
	anthropic, openai := false, false

	for _, kind := range model.EndpointTypes {
		switch kind {
		case "anthropic":
			anthropic = true
		case "openai":
			openai = true
		}
	}

	return anthropic && !openai
}

func reasons(model Model) bool {
	for _, level := range model.ReasoningLevels {
		if level != "none" {
			return true
		}
	}

	return false
}

// ---------------------------------------------------------------- Claude Code

func claudeSettings(in PlanInput) string {
	if in.Scope == ScopeProject {
		return filepath.Join(in.Cwd, ".claude", "settings.local.json")
	}

	if dir := in.Source.Get("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(absolute(in, dir), "settings.json")
	}

	return filepath.Join(in.Home, ".claude", "settings.json")
}

func planClaude(in PlanInput) ([]Item, error) {
	file := claudeSettings(in)
	// Claude Code has no native sign-in for a public gateway; login mode uses
	// the same helper, which then prints an access token (spec Step 3).
	values := []struct {
		value any
		path  []string
	}{
		{tokenCommand(in, "claude-code"), []string{"apiKeyHelper"}},
		{in.Profile.Gateway, []string{"env", "ANTHROPIC_BASE_URL"}},
		{"X-Harness-ID: claude-code", []string{"env", "ANTHROPIC_CUSTOM_HEADERS"}},
		{"1", []string{"env", "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY"}},
		// Under the 15-minute access token of login mode.
		{"600000", []string{"env", "CLAUDE_CODE_API_KEY_HELPER_TTL_MS"}},
	}

	items := make([]Item, 0, len(values))

	for _, v := range values {
		value, err := item(file, KindJSON, v.value, v.path...)
		if err != nil {
			return nil, err
		}

		items = append(items, value)
	}

	return items, nil
}

// ---------------------------------------------------------------- Codex

func codexHome(in PlanInput) string {
	if dir := in.Source.Get("CODEX_HOME"); dir != "" {
		return absolute(in, dir)
	}

	return filepath.Join(in.Home, ".codex")
}

// preferredModels picks the default model of a Codex profile: the first of
// these the gateway lists, else the first model it lists.
var preferredModels = []string{"claude-opus-5.5", "gpt-5.5"}

func defaultModel(models []Model) string {
	for _, preferred := range preferredModels {
		for _, model := range models {
			if model.ID == preferred {
				return preferred
			}
		}
	}

	return models[0].ID
}

func planCodex(in PlanInput) ([]Item, error) {
	if in.Auth == AuthLogin {
		return nil, errLoginPending
	}

	if len(in.Models) == 0 {
		return nil, errNoModels(in.Profile)
	}

	home := codexHome(in)
	config := filepath.Join(home, "config.toml")
	catalog := filepath.Join(home, in.Profile.Provider+".models.json")

	provider := map[string]any{
		"name":                in.Profile.Display,
		"base_url":            in.Profile.API(),
		"wire_api":            "responses",
		"request_max_retries": 0,
		"stream_max_retries":  0,
		"http_headers":        harnessHeaders("codex"),
		"auth": map[string]any{
			"command":             in.HepPath,
			"args":                tokenArgs(in, "codex"),
			"refresh_interval_ms": 600000,
		},
	}

	providerItem, err := item(config, KindTOMLTable, provider, "model_providers", in.Profile.Provider)
	if err != nil {
		return nil, err
	}

	catalogBody, err := codexCatalog(in.Models, in.CodexInstructions)
	if err != nil {
		return nil, err
	}

	items := []Item{
		providerItem,
		{File: catalog, Kind: KindFile, Value: catalogBody, Mode: 0o644},
	}

	model := defaultModel(in.Models)
	// Translated models reject Codex's hosted web search tool.
	selection := []struct {
		key, value string
	}{
		{"model_provider", in.Profile.Provider},
		{"model", model},
		{"model_catalog_json", catalog},
		{"web_search", "disabled"},
	}

	if in.MakeDefault {
		for _, s := range selection {
			value, err := item(config, KindTOMLKey, s.value, s.key)
			if err != nil {
				return nil, err
			}

			items = append(items, value)
		}

		return items, nil
	}

	// A profile file, selected with `codex --profile <provider>`.
	var profile strings.Builder

	profile.WriteString("# Written by `hep gateway install`; `codex --profile " + in.Profile.Provider +
		"` selects " + in.Profile.Display + ".\n")

	for _, s := range selection {
		profile.WriteString(s.key + " = " + strconv.Quote(s.value) + "\n")
	}

	return append(items, Item{
		File: filepath.Join(home, in.Profile.Provider+".config.toml"), Kind: KindFile,
		Value: []byte(profile.String()), Mode: 0o644,
	}), nil
}

type codexReasoning struct {
	Effort      string `json:"effort"`
	Description string `json:"description"`
}

type codexTruncation struct {
	Mode  string `json:"mode"`
	Limit int64  `json:"limit"`
}

// codexModel is one ModelsResponse row (codex-rs ModelInfo): the required
// fields, with a generic template for every maker until hepg serves
// /v1/codex/models (hepg#333). Codex refuses a row without instructions, so
// each row carries the installed Codex's own (codexInstructions).
type codexModel struct {
	TruncationPolicy           codexTruncation  `json:"truncation_policy"`
	Slug                       string           `json:"slug"`
	DisplayName                string           `json:"display_name"`
	BaseInstructions           string           `json:"base_instructions"`
	DefaultReasoningLevel      string           `json:"default_reasoning_level,omitempty"`
	ShellType                  string           `json:"shell_type"`
	Visibility                 string           `json:"visibility"`
	SupportedReasoningLevels   []codexReasoning `json:"supported_reasoning_levels"`
	ExperimentalSupportedTools []string         `json:"experimental_supported_tools"`
	InputModalities            []string         `json:"input_modalities"`
	ContextWindow              int64            `json:"context_window,omitempty"`
	Priority                   int              `json:"priority"`
	SupportedInAPI             bool             `json:"supported_in_api"`
	SupportVerbosity           bool             `json:"support_verbosity"`
}

func codexCatalog(models []Model, instructions string) ([]byte, error) {
	if instructions == "" {
		return nil, errors.New("codex debug models --bundled listed no base instructions to reuse")
	}

	rows := make([]codexModel, 0, len(models))

	for i, model := range models {
		levels := make([]codexReasoning, 0, len(model.ReasoningLevels))
		for _, level := range model.ReasoningLevels {
			if level != "none" {
				levels = append(levels, codexReasoning{Effort: level, Description: level})
			}
		}

		row := codexModel{
			Slug: model.ID, DisplayName: model.Name, ShellType: "shell_command", Visibility: "list",
			SupportedInAPI: true, Priority: i + 1, SupportedReasoningLevels: levels,
			TruncationPolicy:           codexTruncation{Mode: "tokens", Limit: 10000},
			ExperimentalSupportedTools: []string{}, InputModalities: []string{"text"},
			ContextWindow: model.ContextLength, BaseInstructions: instructions,
		}
		if len(levels) > 0 {
			row.DefaultReasoningLevel = levels[0].Effort
			if model.DefaultLevel != "" {
				row.DefaultReasoningLevel = model.DefaultLevel
			}
		}

		rows = append(rows, row)
	}

	body, err := sonic.ConfigStd.MarshalIndent(map[string]any{"models": rows}, "", "  ")
	if err != nil {
		return nil, err
	}

	return append(body, '\n'), nil
}

// ---------------------------------------------------------------- OpenCode

func openCodeConfig(in PlanInput) string {
	dir := in.Source.Get("OPENCODE_CONFIG_DIR")
	if dir == "" {
		base := in.Source.Get("XDG_CONFIG_HOME")
		if !filepath.IsAbs(base) {
			base = filepath.Join(in.Home, ".config")
		}

		dir = filepath.Join(base, "opencode")
	} else {
		dir = absolute(in, dir)
	}

	jsonc := filepath.Join(dir, "opencode.jsonc")
	if _, err := os.Stat(jsonc); err == nil {
		return jsonc
	}

	return filepath.Join(dir, "opencode.json")
}

type openCodeLimit struct {
	Context int64 `json:"context,omitempty"`
	Output  int64 `json:"output"`
}

type openCodeModel struct {
	Name  string        `json:"name"`
	Limit openCodeLimit `json:"limit"`
}

// openCodeOutput is the output limit OpenCode sends; hepg's Standard plan
// refuses requests without one.
const openCodeOutput = 16384

func planOpenCode(in PlanInput) ([]Item, error) {
	if in.Auth == AuthLogin {
		return nil, errLoginPending
	}

	if len(in.Models) == 0 {
		return nil, errNoModels(in.Profile)
	}

	models := make(map[string]openCodeModel, len(in.Models))
	for _, model := range in.Models {
		models[model.ID] = openCodeModel{
			Name: model.Name, Limit: openCodeLimit{Context: model.ContextLength, Output: openCodeOutput},
		}
	}

	// OpenCode runs no key helper and keeps API keys in its own database, so
	// its key goes into a private file of hep's that the configuration
	// references; the configuration itself never holds the key.
	keyFile := filepath.Join(in.CredentialsDir, "opencode-"+in.Profile.Provider+".key")
	provider := map[string]any{
		"name":    in.Profile.Display,
		"package": "@opencode/ai/providers/openai-compatible",
		"settings": map[string]any{
			"baseURL": in.Profile.API(),
			"apiKey":  "{file:" + keyFile + "}",
		},
		"headers": harnessHeaders("opencode"),
		"models":  models,
	}

	value, err := item(openCodeConfig(in), KindJSON, provider, "providers", in.Profile.Provider)
	if err != nil {
		return nil, err
	}

	return []Item{
		value,
		{File: keyFile, Kind: KindFile, Value: in.Key, Mode: 0o600, Secret: true},
	}, nil
}

// ---------------------------------------------------------------- shared

var errLoginPending = errors.New(
	"login mode needs harness sign-in on hepos Gateway (hepg#331, accounts#87), not available yet; " +
		"use --auth key")

func errNoModels(profile Profile) error {
	return fmt.Errorf("%s lists no models for this key; check the workspace's provider connections in %s",
		profile.Gateway, profile.Console)
}

// codexTemplate is the bundled model whose instructions gateway rows reuse;
// any bundled row with instructions serves when it is missing.
const codexTemplate = "gpt-5.5"

// CodexInstructions reads the base instructions of the Codex at path from its
// bundled catalog (`codex debug models --bundled`, no network).
func CodexInstructions(ctx context.Context, run Runner, path string) (string, error) {
	output, err := run(ctx, path, "debug", "models", "--bundled")
	if err != nil {
		return "", fmt.Errorf("read Codex's bundled models (`codex debug models --bundled`): %w", err)
	}

	// The runner merges stderr; the catalog is the JSON object in it.
	if start := bytes.IndexByte(output, '{'); start > 0 {
		output = output[start:]
	}

	var catalog struct {
		Models []struct {
			Slug             string `json:"slug"`
			BaseInstructions string `json:"base_instructions"`
		} `json:"models"`
	}

	if err = sonic.ConfigStd.NewDecoder(bytes.NewReader(output)).Decode(&catalog); err != nil {
		return "", errors.New("read Codex's bundled models (`codex debug models --bundled`): not a model catalog")
	}

	instructions := ""

	for _, model := range catalog.Models {
		if model.Slug == codexTemplate && model.BaseInstructions != "" {
			return model.BaseInstructions, nil
		}

		if instructions == "" {
			instructions = model.BaseInstructions
		}
	}

	if instructions == "" {
		return "", errors.New("codex debug models --bundled listed no base instructions to reuse")
	}

	return instructions, nil
}
