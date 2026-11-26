package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"

	extension "github.com/hepdevorg/hep-cli/harness"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/edit"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Auth modes of an install.
const (
	// AuthKey: the harness gets a hep-v1- key through `hep gateway token`
	// (milestone M0).
	AuthKey = "key"
	// AuthLogin: the harness signs in to hepos itself, or through hep's own
	// sign-in (milestone M1).
	AuthLogin = "login"
)

// Sign-in of a login-mode install: who holds the harness's hepos session.
const (
	// SignInHep: hep's sign-in (`hep login`), handed out by `hep gateway
	// token` (Claude Code, Codex before 0.166) or `hep mcp serve`.
	SignInHep = "hep"
	// SignInHarness: the harness signs in and stores its tokens itself (the
	// omp/Pi extension, the OpenCode plugin, Codex gateway_oauth).
	SignInHarness = "harness"
)

// codexNativeSignIn is the first Codex whose gateway_oauth sends the token as
// a standard Bearer Authorization header (spec "Corrections").
var codexNativeSignIn = Version{0, 166, 0}

// codexRedirectPort is hepg-codex's registered loopback port
// (http://127.0.0.1:43127/callback).
const codexRedirectPort = 43127

// LoginSignIn is who signs harness id at version in to hepos in login mode.
func LoginSignIn(id string, version Version) string {
	switch {
	case id == "claude-code", id == "codex" && version.Less(codexNativeSignIn):
		return SignInHep
	default:
		return SignInHarness
	}
}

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
	// ConfigDir is hep's configuration directory (~/.config/hep), where the
	// extensions report their sign-in (StatusFile).
	ConfigDir string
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
	// Version is the detected version of the harness being planned.
	Version Version
	// HarnessProfile is the omp profile being planned (DefaultOMPProfile or
	// a name); empty for other harnesses.
	HarnessProfile string
	// CodexFileStore lets Codex keep its gateway sign-in in a mode-0600 file
	// (the person opted in to file storage and there is no OS keyring).
	CodexFileStore bool
}

// Harness is one coding harness hep can install into.
type Harness struct {
	Plan func(in PlanInput) ([]Item, error)
	// ID is the --harness value and the X-Harness-ID header.
	ID      string
	Name    string
	Binary  string
	Aliases []string
	// Note is shown next to the harness in the multi-select; KeyNote only
	// in key mode.
	Note    string
	KeyNote string
	// MinKey and MinLogin are the lowest versions that support each mode.
	MinKey   Version
	MinLogin Version
	// Package names the distribution hep supports when an older one shares
	// the binary's name (Pi's previous npm package), for the version error.
	Package string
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
			// Before 0.166 login mode signs Codex in through hep (auth.command).
			MinKey: Version{0, 164, 0}, MinLogin: Version{0, 164, 0},
			Plan: planCodex,
		},
		{
			ID: "opencode", Name: "OpenCode", Binary: "opencode",
			KeyNote: "keeps the key in a plaintext mode-0600 file; needs --opencode-key-file",
			MinKey:  Version{2, 1, 0}, MinLogin: Version{2, 1, 0},
			Plan: planOpenCode,
		},
		{
			ID: "pi", Name: "Pi", Binary: "pi",
			MinKey: Version{1, 5, 2}, MinLogin: Version{1, 5, 2},
			// The earlier @mariozechner/pi-coding-agent (0.x) also installs `pi`.
			Package: "@earendil-works/pi-coding-agent",
			Plan:    planPi,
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

// RunsHep reports whether the harness's configuration runs hep for auth:
// its key helper in key mode (OpenCode reads a key file instead), or
// `hep gateway token` where hep's session signs it in.
func (d Detected) RunsHep(auth string) bool {
	if auth == AuthLogin {
		return LoginSignIn(d.ID, d.Version) == SignInHep
	}

	return d.ID != "opencode"
}

// tokenCommand is the shell command a harness runs for its credential. It
// names the credential (--auth): the helper never infers it from what the
// manifest says, which a half-applied mode switch could leave behind.
func tokenCommand(in PlanInput, harness string) string {
	return in.HepCommand + " " + strings.Join(tokenArgs(in, harness), " ")
}

func tokenArgs(in PlanInput, harness string) []string {
	return []string{"gateway", "token", "--harness", harness, "--env", in.Profile.Name, "--auth", in.Auth}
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
func dirVar(source config.Source, name string) (string, error) {
	dir := source.Get(name)
	if dir == "" {
		return "", nil
	}

	if !filepath.IsAbs(dir) {
		return "", exit.New(exit.Usage, name+" must be an absolute path; set it to one or unset it")
	}

	return filepath.Clean(dir), nil
}

// ---------------------------------------------------------------- omp

// DefaultOMPProfile names omp's default profile in hep's install records and
// its --omp-profile flag.
const DefaultOMPProfile = "default"

// ompProfiled reports whether harness id installs per omp profile.
func ompProfiled(id string) bool { return id == "omp" }

// CheckOMPProfile refuses a name omp refuses as a profile (omp v19.2.1,
// packages/utils/src/dirs.ts normalizeProfileName); DefaultOMPProfile is the
// default profile.
func CheckOMPProfile(name string) error {
	if name != DefaultOMPProfile && !validOMPProfile(name) {
		return exit.New(exit.Usage, "not a valid omp profile name (omp refuses it too): "+
			"lowercase letters, digits, '.', '_' and '-', not ending in '.'")
	}

	return nil
}

// validOMPProfile reports whether omp accepts name as a profile's.
func validOMPProfile(name string) bool {
	return ompProfileName.MatchString(name) && !strings.HasSuffix(name, ".") && !windowsReserved.MatchString(name)
}

// ActiveOMPProfile is the profile omp runs with under source: OMP_PROFILE,
// or PI_PROFILE when OMP_PROFILE is unset (trimmed; empty or "default" is
// DefaultOMPProfile).
func ActiveOMPProfile(source config.Source) (string, error) {
	variable := "OMP_PROFILE"

	profile, ok := source["OMP_PROFILE"]
	if !ok {
		variable, profile = "PI_PROFILE", source.Get("PI_PROFILE")
	}

	profile = strings.TrimSpace(profile)
	if profile == "" {
		return DefaultOMPProfile, nil
	}

	if err := CheckOMPProfile(profile); err != nil {
		return "", exit.New(exit.Usage, variable+" is "+err.Error())
	}

	return profile, nil
}

// ompRoot is omp's configuration root: PI_CONFIG_DIR (default ".omp"), which
// omp joins to the home directory even when it is absolute.
func ompRoot(source config.Source, home string) string {
	configDir := source.Get("PI_CONFIG_DIR")
	if configDir == "" {
		configDir = ".omp"
	}

	return filepath.Join(home, configDir)
}

// OMPProfiles lists omp's profiles: DefaultOMPProfile, then by name every
// <root>/profiles/<name> with an agent directory whose name omp accepts.
func OMPProfiles(source config.Source, home string) ([]string, error) {
	profiles := []string{DefaultOMPProfile}

	dir := filepath.Join(ompRoot(source, home), "profiles")

	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return profiles, nil
	}

	if err != nil {
		return nil, err
	}

	for _, entry := range entries {
		name := entry.Name()
		if name == DefaultOMPProfile || CheckOMPProfile(name) != nil {
			continue
		}

		if info, err := os.Stat(filepath.Join(dir, name, "agent")); err == nil && info.IsDir() {
			profiles = append(profiles, name)
		}
	}

	return profiles, nil
}

// OMPAgentDir is the agent directory of omp's profile, following omp
// v19.2.1's directory rules (packages/utils/src/dirs.ts): a named profile is
// <root>/profiles/<name>/agent; the default profile is PI_CODING_AGENT_DIR,
// unless that is the agent directory of the profile PI_PROFILE names (omp
// passes both to its children when it runs a profile), else <root>/agent.
func OMPAgentDir(source config.Source, home, profile string) (string, error) {
	if profile == "" {
		return "", errors.New("gateway: no omp profile named")
	}

	if err := CheckOMPProfile(profile); err != nil {
		return "", err
	}

	root := ompRoot(source, home)

	if profile != DefaultOMPProfile {
		return filepath.Join(root, "profiles", profile, "agent"), nil
	}

	agentDir, err := dirVar(source, "PI_CODING_AGENT_DIR")
	if err != nil {
		return "", err
	}

	// A profile's directory omp passed down along with PI_PROFILE is not the
	// default profile's.
	inherited := strings.TrimSpace(source.Get("PI_PROFILE"))
	if agentDir != "" && (inherited == "" || inherited == DefaultOMPProfile || !validOMPProfile(inherited) ||
		agentDir != filepath.Join(root, "profiles", inherited, "agent")) {
		return agentDir, nil
	}

	return filepath.Join(root, "agent"), nil
}

// ompAgentDir is the agent directory of the omp profile in plans.
func ompAgentDir(in PlanInput) (string, error) {
	return OMPAgentDir(in.Source, in.Home, in.HarnessProfile)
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
			" has not been migrated to models.yml yet; run omp once so it migrates, then run hep install gateway again")
	}

	return yml, nil
}

func planOMP(in PlanInput) ([]Item, error) {
	if in.Auth == AuthLogin {
		dir, err := ompAgentDir(in)
		if err != nil {
			return nil, err
		}

		return planExtension(in, "omp", filepath.Join(dir, "extensions"))
	}

	provider := map[string]any{
		"baseUrl":   in.Profile.API(),
		"api":       "openai-completions",
		"auth":      "apiKey",
		"apiKey":    "!" + tokenCommand(in, "omp"),
		"headers":   harnessHeaders("omp"),
		"discovery": map[string]any{"type": "proxy"},
	}

	// Proxy discovery maps only the anthropic and openai (Chat) endpoint
	// types to a wire; a model the gateway serves natively on Messages or
	// Responses gets that wire here, so it never goes through a translation.
	overrides := map[string]any{}

	for _, model := range in.Models {
		if wire := modelWire(model); wire != wireChat {
			overrides[model.ID] = map[string]any{"api": wire}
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

// piAgentDir is PI_CODING_AGENT_DIR, else ~/.pi/agent. A PI_CODING_AGENT_DIR
// that is the agent directory of the omp profile PI_PROFILE names is omp's,
// passed down by an omp running that profile, never Pi's.
func piAgentDir(in PlanInput) (string, error) {
	dir, err := dirVar(in.Source, "PI_CODING_AGENT_DIR")
	if err != nil {
		return "", err
	}

	profile := strings.TrimSpace(in.Source.Get("PI_PROFILE"))
	if dir == "" || validOMPProfile(profile) &&
		dir == filepath.Join(ompRoot(in.Source, in.Home), "profiles", profile, "agent") {
		dir = filepath.Join(in.Home, ".pi", "agent")
	}

	return dir, nil
}

type piModel struct {
	ThinkingLevelMap map[string]*string `json:"thinkingLevelMap,omitempty"`
	API              string             `json:"api,omitempty"`
	BaseURL          string             `json:"baseUrl,omitempty"`
	ID               string             `json:"id"`
	Name             string             `json:"name"`
	Input            []string           `json:"input,omitempty"`
	ContextWindow    int64              `json:"contextWindow,omitempty"`
	MaxTokens        int64              `json:"maxTokens,omitempty"`
	Reasoning        bool               `json:"reasoning,omitempty"`
}

func planPi(in PlanInput) ([]Item, error) {
	if in.Auth == AuthLogin {
		dir, err := piAgentDir(in)
		if err != nil {
			return nil, err
		}

		return planExtension(in, "pi", filepath.Join(dir, "extensions"))
	}

	if len(in.Models) == 0 {
		return nil, errNoModels(in.Profile)
	}

	models := make([]piModel, 0, len(in.Models))
	for _, model := range in.Models {
		entry := piModel{
			ID: model.ID, Name: model.Name, ContextWindow: model.ContextLength, MaxTokens: model.MaxOutputTokens,
			Reasoning: reasons(model), Input: imageInput(model), ThinkingLevelMap: piThinking(model),
		}
		// Each model uses the wire the gateway serves it on natively; the
		// Anthropic SDK appends /v1/messages to the gateway origin itself.
		switch modelWire(model) {
		case wireMessages:
			entry.API, entry.BaseURL = wireMessages, in.Profile.Gateway
		case wireResponses:
			entry.API = wireResponses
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

// The wires a harness can talk to a gateway model over, by their omp/Pi names.
const (
	wireMessages  = "anthropic-messages"
	wireResponses = "openai-responses"
	wireChat      = "openai-completions"
)

// modelWire is the wire a harness uses for model: the first endpoint type
// the gateway lists (it lists the wires it serves the model on natively,
// preferred first), or, listing none, Messages for Claude models by maker or
// ID and Chat Completions for the rest.
func modelWire(model Model) string {
	for _, endpoint := range model.EndpointTypes {
		switch endpoint {
		case "anthropic":
			return wireMessages
		case "openai-responses":
			return wireResponses
		case "openai":
			return wireChat
		}
	}

	if len(model.EndpointTypes) == 0 && (model.OwnedBy == "anthropic" || strings.HasPrefix(model.ID, "claude-") ||
		strings.HasPrefix(model.ID, "anthropic/")) {
		return wireMessages
	}

	return wireChat
}

// imageInput is the input of a model as omp and Pi name it: text, plus image
// when the gateway lists image input; nil (text only, the harness default)
// when the gateway lists no modalities.
func imageInput(model Model) []string {
	if slices.Contains(model.InputModalities, "image") {
		return []string{"text", "image"}
	}

	return nil
}

// piLevels are Pi's thinking levels other than off, lowest first.
var piLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// piThinking maps Pi's thinking levels onto the efforts the gateway lists
// for model: each listed level as itself, the rest unsupported (null), and
// off unsupported when the model cannot turn thinking off. Nil when the
// model does not reason (Pi's provider defaults).
func piThinking(model Model) map[string]*string {
	if !reasons(model) {
		return nil
	}

	levels := make(map[string]*string, len(piLevels)+1)

	for _, level := range piLevels {
		levels[level] = nil

		if slices.Contains(model.ReasoningLevels, level) {
			levels[level] = &level
		}
	}

	if !thinkingToggles(model) {
		levels["off"] = nil
	}

	return levels
}

// thinkingToggles reports whether model's thinking can be turned off: the
// gateway lists the none effort or Anthropic's disabled thinking type.
func thinkingToggles(model Model) bool {
	return slices.Contains(model.ReasoningLevels, "none") || slices.Contains(model.ThinkingTypes, "disabled")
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

	dir, err := dirVar(in.Source, "CLAUDE_CONFIG_DIR")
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
	type value struct {
		value any
		path  []string
	}

	values := []value{
		{tokenCommand(in, "claude-code"), []string{"apiKeyHelper"}},
		{in.Profile.Gateway, []string{"env", "ANTHROPIC_BASE_URL"}},
		{"X-Harness-ID: claude-code", []string{"env", "ANTHROPIC_CUSTOM_HEADERS"}},
		{"1", []string{"env", "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY"}},
		// Under the 15-minute access token of login mode (helperCache).
		{strconv.FormatInt(helperCache.Milliseconds(), 10), []string{"env", "CLAUDE_CODE_API_KEY_HELPER_TTL_MS"}},
	}

	subscription := false

	for _, model := range in.Models {
		// Claude Code sizes a model (output limit, effort, thinking, betas)
		// and resolves its opus/sonnet/haiku aliases by Anthropic's model
		// IDs; modelOverrides makes it treat the gateway's ID as that model.
		if strings.HasPrefix(model.NativeModelID, "claude-") && model.NativeModelID != model.ID {
			values = append(values, value{model.ID, []string{"modelOverrides", model.NativeModelID}})
		}

		subscription = subscription || modelWire(model) == wireMessages && model.Billing == "provider_subscription"
	}

	// Signed in with its own subscription, Claude Code caches its prompt for
	// an hour; with any other credential, five minutes. Through the gateway
	// it holds a gateway key, so a person whose Claude models bill to their
	// own subscription gets the hour back.
	if subscription {
		values = append(values, value{"1", []string{"env", "ENABLE_PROMPT_CACHING_1H"}})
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
	dir, err := dirVar(in.Source, "CODEX_HOME")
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
	if in.Auth != AuthLogin && len(in.Models) == 0 {
		return nil, errNoModels(in.Profile)
	}

	home, err := codexHome(in)
	if err != nil {
		return nil, err
	}

	config := filepath.Join(home, "config.toml")
	provider := map[string]any{
		"name":                in.Profile.Display,
		"base_url":            in.Profile.API(),
		"wire_api":            "responses",
		"request_max_retries": 0,
		"stream_max_retries":  0,
		"http_headers":        harnessHeaders("codex"),
	}

	// Translated models reject Codex's hosted web search tool.
	selection := []struct {
		key, value string
	}{
		{"model_provider", in.Profile.Provider},
		{"web_search", "disabled"},
	}

	// Both modes read the live catalog from the gateway (model_catalog_url,
	// same origin as base_url): each model's own facts (context, efforts,
	// modalities, verbosity, a ChatGPT plan's own model metadata), never a
	// static template.
	provider["model_catalog_url"] = in.Profile.API() + "/codex/models"

	if in.Auth == AuthLogin {
		if err := codexSignIn(in, provider); err != nil {
			return nil, err
		}
	} else {
		provider["auth"] = codexCommandAuth(in)
		selection = append(selection, struct{ key, value string }{"model", defaultModel(in.Models)})
	}

	providerItem, err := item(config, KindTOMLTable, provider, "model_providers", in.Profile.Provider)
	if err != nil {
		return nil, err
	}

	items := []Item{providerItem}

	// The selection goes into config.toml (--make-default) or into a profile
	// file that `codex --profile <provider>` selects. Codex itself writes
	// settings into the profile it runs (its TUI state, /model), so hep
	// manages only its own keys there, not the whole file.
	file := filepath.Join(home, in.Profile.Provider+".config.toml")
	if in.MakeDefault {
		file = config
	}

	for _, s := range selection {
		value, err := item(file, KindTOMLKey, s.value, s.key)
		if err != nil {
			return nil, err
		}

		items = append(items, value)
	}

	return items, nil
}

func codexCommandAuth(in PlanInput) map[string]any {
	return map[string]any{
		"command":             in.HepPath,
		"args":                tokenArgs(in, "codex"),
		"refresh_interval_ms": helperCache.Milliseconds(),
		// Above hep's own bound on the token path (tokenTimeout, twice), so
		// Codex never kills hep between a refresh and storing its result.
		"timeout_ms": helperTimeout.Milliseconds(),
	}
}

// helperTimeout is how long Codex waits for `hep gateway token`.
const helperTimeout = 60 * time.Second

// codexSignIn configures login mode: Codex 0.166 and later sign in natively
// (gateway_oauth, client hepg-codex, browser PKCE through the fixed loopback
// port), older ones through hep's session (auth.command). Without a `model`,
// Codex starts on the catalog's first model.
func codexSignIn(in PlanInput, provider map[string]any) error {
	if LoginSignIn("codex", in.Version) == SignInHep {
		provider["auth"] = codexCommandAuth(in)

		return nil
	}

	oauth := map[string]any{
		"client_id":         CodexClient,
		"authorization_url": in.Profile.Issuer + "/oauth/authorize",
		"token_url":         in.Profile.Issuer + "/oauth/token",
		"resource":          GatewayResource,
		// The issuer requires openid and refuses offline_access (accounts#93).
		"scopes":        signInScopes,
		"redirect_port": codexRedirectPort,
	}

	if in.CodexFileStore {
		// gateway_oauth.credentials_store arrived in Codex 0.167; 0.166
		// refuses the whole configuration with it.
		if in.Version.Less(codexFileStore) {
			return exit.New(exit.Blocked, "Codex "+in.Version.String()+" can keep its hepos sign-in only in the "+
				"OS credential store, which is unavailable; upgrade Codex to "+codexFileStore.String()+
				" or later, or install Codex with --auth key")
		}

		oauth["credentials_store"] = "file"
	}

	provider["gateway_oauth"] = oauth

	return nil
}

// codexFileStore is the first Codex with gateway_oauth.credentials_store.
var codexFileStore = Version{0, 167, 0}

// CodexCanStoreInFile reports whether Codex at version can keep its
// gateway sign-in in a file (gateway_oauth.credentials_store).
func CodexCanStoreInFile(version Version) bool { return !version.Less(codexFileStore) }

// codexEffectiveCatalog refuses a Codex plan whose files would still set
// model_catalog_json once applied (a person's own, one restoring would bring
// back, or one in the profile file): Codex reads that static catalog instead
// of the provider's model_catalog_url, and TOML cannot unset it in a profile.
func codexEffectiveCatalog(changes []*Change, items []Item) error {
	planned := map[string]*Change{}
	for _, change := range changes {
		planned[change.Path] = change
	}

	seen := map[string]bool{}

	for _, item := range items {
		if item.Kind != KindTOMLKey && item.Kind != KindTOMLTable || seen[item.File] {
			continue
		}

		seen[item.File] = true

		var content []byte

		if change, ok := planned[item.File]; ok {
			if change.Delete {
				continue
			}

			content = change.After
		} else {
			current, _, _, err := readFile(item.File)
			if err != nil {
				return err
			}

			content = current
		}

		if _, found, err := edit.TOMLGetKey(content, "model_catalog_json"); err != nil {
			return layoutError(item.File, err)
		} else if found {
			return exit.New(exit.Blocked, item.File+" would set model_catalog_json, which Codex uses instead of "+
				"the hepos Gateway catalog; remove it and re-run")
		}
	}

	return nil
}

// ---------------------------------------------------------------- OpenCode

// openCodeConfigDir is OpenCode's global configuration directory.
func openCodeConfigDir(in PlanInput) (string, error) {
	dir, err := dirVar(in.Source, "OPENCODE_CONFIG_DIR")
	if err != nil || dir != "" {
		return dir, err
	}

	base := in.Source.Get("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		base = filepath.Join(in.Home, ".config")
	}

	return filepath.Join(base, "opencode"), nil
}

func openCodeConfig(in PlanInput) (string, error) {
	dir, err := openCodeConfigDir(in)
	if err != nil {
		return "", err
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

// openCodeReasoning is models.dev's capabilities.reasoning, from which
// OpenCode builds a model's thinking variants itself.
type openCodeReasoning struct {
	Effort    []string `json:"effort,omitempty"`
	Supported bool     `json:"supported"`
	Toggle    bool     `json:"toggle,omitempty"`
}

type openCodeCapabilities struct {
	Reasoning *openCodeReasoning `json:"reasoning,omitempty"`
	Input     []string           `json:"input,omitempty"`
	Output    []string           `json:"output"`
	Tools     bool               `json:"tools"`
}

type openCodeModel struct {
	Capabilities *openCodeCapabilities `json:"capabilities,omitempty"`
	Name         string                `json:"name"`
	Package      string                `json:"package,omitempty"`
	Limit        openCodeLimit         `json:"limit"`
}

// openCodeOutput is the output limit OpenCode sends for a model the gateway
// lists no output limit for; hepg's Standard plan refuses requests without
// one.
const openCodeOutput = 16384

// openCodePackage is the OpenCode package that speaks a model's wire:
// OpenAI's own for OpenAI's models on Responses (its native request shape),
// the compatible ones otherwise; empty for the provider's Chat Completions.
func openCodePackage(model Model) string {
	switch modelWire(model) {
	case wireMessages:
		return "@opencode/ai/providers/anthropic-compatible"
	case wireResponses:
		if model.OwnedBy == "openai" {
			return "@opencode/ai/providers/openai"
		}

		return "@opencode/ai/providers/openai-compatible-responses"
	default:
		return ""
	}
}

// openCodeCapabilitiesOf is what OpenCode needs to know of model, when the
// gateway lists it: input (models.dev names documents pdf) and the efforts
// it builds variants from, with a toggle when thinking can be turned off.
func openCodeCapabilitiesOf(model Model) *openCodeCapabilities {
	var input []string

	for _, modality := range model.InputModalities {
		switch modality {
		case "text", "image":
			input = append(input, modality)
		case "file":
			input = append(input, "pdf")
		}
	}

	var reasoning *openCodeReasoning

	if len(model.ReasoningLevels) > 0 {
		reasoning = &openCodeReasoning{}

		if reasons(model) {
			reasoning.Supported, reasoning.Toggle = true, thinkingToggles(model)
			for _, level := range model.ReasoningLevels {
				if level != "none" {
					reasoning.Effort = append(reasoning.Effort, level)
				}
			}
		}
	}

	if input == nil && reasoning == nil {
		return nil
	}

	return &openCodeCapabilities{Tools: true, Input: input, Output: []string{"text"}, Reasoning: reasoning}
}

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
		dir, err := openCodeConfigDir(in)
		if err != nil {
			return nil, err
		}

		// OpenCode discovers plugin directories in plugins/ by themselves.
		return planExtension(in, "opencode", filepath.Join(dir, "plugins"))
	}

	if len(in.Models) == 0 {
		return nil, errNoModels(in.Profile)
	}

	models := make(map[string]openCodeModel, len(in.Models))
	for _, model := range in.Models {
		output := model.MaxOutputTokens
		if output <= 0 {
			output = openCodeOutput
		}

		// OpenCode substitutes {env:…} and {file:…} in its raw configuration
		// text, so a name from the gateway never carries a brace.
		models[model.ID] = openCodeModel{
			Name: openCodeBraces.Replace(model.Name), Package: openCodePackage(model),
			Capabilities: openCodeCapabilitiesOf(model),
			Limit:        openCodeLimit{Context: model.ContextLength, Output: output},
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

func errNoModels(profile Profile) error {
	return fmt.Errorf("%s lists no models for this key; check the workspace's provider connections in %s",
		profile.Gateway, profile.Console)
}

// ExtensionDir is the directory name of the hepos extension or plugin.
func ExtensionDir(profile Profile) string { return "hepos-gateway-" + profile.Provider }

// StatusFile is where the hepos extension for harness installed in dir
// reports its sign-in for profile (no tokens; `hep status` reads
// it). The name carries a hash of dir, so a report from an extension in
// another directory (another omp profile) is never taken for this one's.
func StatusFile(configDir string, profile Profile, harness, dir string) string {
	sum := sha256.Sum256([]byte(dir))

	return filepath.Join(manifestDir(configDir), "sessions",
		harness+"-"+profile.Name+"-"+hex.EncodeToString(sum[:4])+".json")
}

// extensionProfile is the profile.json hep writes next to an extension's
// entry: everything the extension needs to know, from the compiled-in
// profile.
type extensionProfile struct {
	Harness    string `json:"harness"`
	Provider   string `json:"provider"`
	Name       string `json:"name"`
	Gateway    string `json:"gateway"`
	Issuer     string `json:"issuer"`
	ClientID   string `json:"client_id"`
	StatusFile string `json:"status_file,omitempty"`
}

// planExtension installs the hepos extension for harness into
// parent/hepos-gateway-<provider>/: its two modules and its profile.json.
func planExtension(in PlanInput, harness, parent string) ([]Item, error) {
	modules, err := extension.Extension(harness)
	if err != nil {
		return nil, err
	}

	dir := filepath.Join(parent, ExtensionDir(in.Profile))

	profile, err := sonic.ConfigStd.MarshalIndent(extensionProfile{
		Harness: harness, Provider: in.Profile.Provider, Name: in.Profile.Display, Gateway: in.Profile.Gateway,
		Issuer: in.Profile.Issuer, ClientID: ExtensionClient(harness),
		StatusFile: StatusFile(in.ConfigDir, in.Profile, harness, dir),
	}, "", "  ")
	if err != nil {
		return nil, err
	}

	return []Item{
		{File: filepath.Join(dir, extension.Entry), Kind: KindFile, Value: modules[extension.Entry], Mode: 0o644},
		{File: filepath.Join(dir, extension.Shared), Kind: KindFile, Value: modules[extension.Shared], Mode: 0o644},
		{File: filepath.Join(dir, "profile.json"), Kind: KindFile, Value: append(profile, '\n'), Mode: 0o644},
	}, nil
}
