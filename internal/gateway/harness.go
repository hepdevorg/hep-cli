package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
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
			Note:   "keeps the key in a plaintext mode-0600 file; needs --opencode-key-file",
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

// RunsHep reports whether the harness's configuration runs hep (its key
// helper); OpenCode reads a key file instead.
func (h Harness) RunsHep() bool { return h.ID != "opencode" }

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

// dirVar is the directory environment variable name, which must be absolute:
// a harness resolves a relative one against its own working directory, which
// hep cannot know. Unset is "".
func dirVar(in PlanInput, name string) (string, error) {
	dir := in.Source.Get(name)
	if dir == "" {
		return "", nil
	}

	if !filepath.IsAbs(dir) {
		return "", exit.New(exit.Usage, name+" must be an absolute path; set it to one or unset it")
	}

	return filepath.Clean(dir), nil
}

// ---------------------------------------------------------------- omp

// ompAgentDir follows omp v19.1.1's directory rules (packages/utils/src/
// dirs.ts): OMP_PROFILE, or PI_PROFILE when OMP_PROFILE is unset, selects
// ~/.omp/profiles/<name>/agent (trimmed; empty or "default" is the default
// profile); PI_CONFIG_DIR replaces `.omp` and is always joined to the home
// directory; PI_CODING_AGENT_DIR replaces the default profile's agent
// directory.
func ompAgentDir(in PlanInput) (string, error) {
	variable := "OMP_PROFILE"

	profile, ok := in.Source["OMP_PROFILE"]
	if !ok {
		variable, profile = "PI_PROFILE", in.Source.Get("PI_PROFILE")
	}

	profile = strings.TrimSpace(profile)
	if profile == "default" {
		profile = ""
	}

	if profile != "" && (!ompProfileName.MatchString(profile) || strings.HasSuffix(profile, ".") ||
		windowsReserved.MatchString(profile)) {
		return "", exit.New(exit.Usage, variable+" is not a valid omp profile name (omp refuses it too): "+
			"lowercase letters, digits, '.', '_' and '-', not ending in '.'")
	}

	// PI_CODING_AGENT_DIR replaces only the default profile's directory; a
	// named profile ignores it.
	if profile == "" {
		agentDir, err := dirVar(in, "PI_CODING_AGENT_DIR")
		if err != nil {
			return "", err
		}

		if agentDir != "" {
			return agentDir, nil
		}
	}

	// omp joins PI_CONFIG_DIR to the home directory even when it is absolute.
	configDir := in.Source.Get("PI_CONFIG_DIR")
	if configDir == "" {
		configDir = ".omp"
	}

	root := filepath.Join(in.Home, configDir)

	if profile != "" {
		return filepath.Join(root, "profiles", profile, "agent"), nil
	}

	return filepath.Join(root, "agent"), nil
}

// ompProfileName and windowsReserved are omp's profile name rules.
var (
	ompProfileName  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	windowsReserved = regexp.MustCompile(`(?i)^(?:CON|PRN|AUX|NUL|COM[0-9]|LPT[0-9])(?:\..*)?$`)
)

// ompModelsFile is models.yml, or an existing models.yaml without one. A
// legacy models.json alone has not been migrated yet: omp migrates it only
// while no models.yml exists, so writing one would hide its providers.
func ompModelsFile(dir string) (string, error) {
	yml := filepath.Join(dir, "models.yml")
	yaml := filepath.Join(dir, "models.yaml")

	if _, err := os.Stat(yml); !errors.Is(err, fs.ErrNotExist) {
		return yml, err
	}

	if _, err := os.Stat(yaml); !errors.Is(err, fs.ErrNotExist) {
		return yaml, err
	}

	if _, err := os.Stat(filepath.Join(dir, "models.json")); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return "", err
		}

		return "", exit.New(exit.Blocked, filepath.Join(dir, "models.json")+
			" has not been migrated to models.yml yet; run omp once so it migrates, then run hep gateway install again")
	}

	return yml, nil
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

	// Proxy discovery picks a model's wire from its listed endpoint types,
	// which a slug of the plain listing lacks; Claude models get Messages
	// explicitly, the rest the provider's Chat Completions.
	overrides := map[string]any{}

	for _, model := range in.Models {
		if messagesWire(model) {
			overrides[model.ID] = map[string]any{"api": "anthropic-messages"}
		}
	}

	if len(overrides) > 0 {
		provider["modelOverrides"] = overrides
	}

	dir, err := ompAgentDir(in)
	if err != nil {
		return nil, err
	}

	file, err := ompModelsFile(dir)
	if err != nil {
		return nil, err
	}

	value, err := item(file, KindYAML, provider, "providers", in.Profile.Provider)
	if err != nil {
		return nil, err
	}

	return []Item{value}, nil
}

// ---------------------------------------------------------------- Pi

func piAgentDir(in PlanInput) (string, error) {
	dir, err := dirVar(in, "PI_CODING_AGENT_DIR")
	if dir == "" && err == nil {
		dir = filepath.Join(in.Home, ".pi", "agent")
	}

	return dir, err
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
		// Claude models use their native Messages wire; the Anthropic SDK
		// appends /v1/messages itself.
		if messagesWire(model) {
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

	dir, err := piAgentDir(in)
	if err != nil {
		return nil, err
	}

	value, err := item(
		filepath.Join(dir, "models.json"),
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

// messagesWire reports whether a harness talks to model over Anthropic
// Messages rather than Chat Completions: when the gateway lists an Anthropic
// endpoint for it, or, listing no endpoint types, when it is a Claude model
// by maker or ID. A model served only over an OpenAI wire stays on Chat, its
// native protocol.
func messagesWire(model Model) bool {
	if len(model.EndpointTypes) > 0 {
		return slices.Contains(model.EndpointTypes, "anthropic")
	}

	return model.OwnedBy == "anthropic" || strings.HasPrefix(model.ID, "claude-") ||
		strings.HasPrefix(model.ID, "anthropic/")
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

func claudeSettings(in PlanInput) (string, error) {
	if in.Scope == ScopeProject {
		dir := filepath.Join(in.Cwd, ".claude")
		file := filepath.Join(dir, "settings.local.json")

		return file, noSymlinks(dir, file)
	}

	dir, err := dirVar(in, "CLAUDE_CONFIG_DIR")
	if err != nil || dir != "" {
		return filepath.Join(dir, "settings.json"), err
	}

	return filepath.Join(in.Home, ".claude", "settings.json"), nil
}

// noSymlinks refuses paths that are symlinks (missing ones are fine): a
// cloned repository could point its project's local settings at the user's
// own, or at its tracked .claude/settings.json, which would publish them.
func noSymlinks(paths ...string) error {
	for _, path := range paths {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return err
		}

		if info.Mode()&fs.ModeSymlink != 0 {
			return exit.New(exit.Blocked, path+" is a symlink; hep will not edit project settings through one")
		}
	}

	return nil
}

func planClaude(in PlanInput) ([]Item, error) {
	file, err := claudeSettings(in)
	if err != nil {
		return nil, err
	}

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

func codexHome(in PlanInput) (string, error) {
	dir, err := dirVar(in, "CODEX_HOME")
	if dir == "" && err == nil {
		dir = filepath.Join(in.Home, ".codex")
	}

	return dir, err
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

	home, err := codexHome(in)
	if err != nil {
		return nil, err
	}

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
		profile.WriteString(s.key + " = " + tomlString(s.value) + "\n")
	}

	return append(items, Item{
		File: filepath.Join(home, in.Profile.Provider+".config.toml"), Kind: KindFile,
		Value: []byte(profile.String()), Mode: 0o644,
	}), nil
}

// tomlString is value as a TOML basic string: only the escapes TOML defines.
func tomlString(value string) string {
	var b strings.Builder

	b.Grow(len(value) + 2)
	b.WriteByte('"')

	for _, r := range value {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}

	b.WriteByte('"')

	return b.String()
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

func openCodeConfig(in PlanInput) (string, error) {
	dir, err := dirVar(in, "OPENCODE_CONFIG_DIR")
	if err != nil {
		return "", err
	}

	if dir == "" {
		base := in.Source.Get("XDG_CONFIG_HOME")
		if !filepath.IsAbs(base) {
			base = filepath.Join(in.Home, ".config")
		}

		dir = filepath.Join(base, "opencode")
	}

	jsonc := filepath.Join(dir, "opencode.jsonc")
	if _, err := os.Stat(jsonc); err == nil {
		return jsonc, nil
	}

	return filepath.Join(dir, "opencode.json"), nil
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

var openCodeBraces = strings.NewReplacer("{", "(", "}", ")")

// OpenCodeKeyFile is OpenCode's private key file in hep's credential
// directory.
func OpenCodeKeyFile(credentialsDir string, profile Profile) string {
	return filepath.Join(credentialsDir, "opencode-"+profile.Provider+".key")
}

// OpenCodeKeyStale reports whether OpenCode's key file lacks key: install
// (an OpenCode install) records another key or no key file, or the file
// itself is missing, unsafe to read, or holds another key.
func OpenCodeKeyStale(install *Install, credentialsDir string, profile Profile, key []byte) bool {
	path := OpenCodeKeyFile(credentialsDir, profile)

	record := install.Files[path]
	if record == nil {
		return true
	}

	recorded := false

	for _, value := range record.Values {
		if value.Kind == KindFile && value.Hash == digest(key) {
			recorded = true
		}
	}

	if !recorded {
		return true
	}

	current, err := credentials.ReadPrivateFile(path)

	return err != nil || !bytes.Equal(current, key)
}

func planOpenCode(in PlanInput) ([]Item, error) {
	if in.Auth == AuthLogin {
		return nil, errLoginPending
	}

	if len(in.Models) == 0 {
		return nil, errNoModels(in.Profile)
	}

	models := make(map[string]openCodeModel, len(in.Models))
	for _, model := range in.Models {
		// OpenCode substitutes {env:…} and {file:…} in its raw configuration
		// text, so a name from the gateway never carries a brace.
		models[model.ID] = openCodeModel{
			Name:  openCodeBraces.Replace(model.Name),
			Limit: openCodeLimit{Context: model.ContextLength, Output: openCodeOutput},
		}
	}

	// OpenCode runs no key helper and keeps API keys in its own database, so
	// its key goes into a private file of hep's that the configuration
	// references; the configuration itself never holds the key.
	keyFile := OpenCodeKeyFile(in.CredentialsDir, in.Profile)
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

	config, err := openCodeConfig(in)
	if err != nil {
		return nil, err
	}

	value, err := item(config, KindJSON, provider, "providers", in.Profile.Provider)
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
