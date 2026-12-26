package gateway

import (
	"bytes"
	"context"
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
	// AuthKey: the harness gets a hep_ key through `hep gateway token`
	// (milestone M0).
	AuthKey = "key"
	// AuthLogin: the harness signs in to hepos itself, or through hep's own
	// sign-in (milestone M1).
	AuthLogin = "login"
)

// Sign-in of a login-mode install: who holds the harness's hepos session.
const (
	// SignInHep: hep's sign-in (`hep login`), handed out by `hep gateway
	// token` (Claude Code, Copilot CLI, Codex before 0.166) or `hep
	// mcp serve`.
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
	// grok: only an earlier build of hep set its models up.
	case id == "claude-code", id == "copilot", id == "grok", id == "codex" && version.Less(codexNativeSignIn):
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
	// CodexInstructions are the base instructions of the installed Codex's
	// own bundled model catalog, which every gateway model row reuses.
	CodexInstructions string
	// Version is the detected version of the harness being planned.
	Version Version
	// HarnessProfile is the omp profile being planned (DefaultOMPProfile or
	// a name); empty for other harnesses.
	HarnessProfile string
	// CodexFileStore lets Codex keep its gateway sign-in in a mode-0600 file
	// (there is no OS keyring).
	CodexFileStore bool
	// CodexDevice lets Codex sign in with a link and a code where it cannot
	// open a browser (CodexDeviceGrant).
	CodexDevice bool
	// CodexCatalog is the model list hep read for Codex.
	CodexCatalog CodexCatalog
	// CodexModel is the person's own model in Codex's config.toml, and
	// CodexSelecting the configuration files that select hepos though hep did
	// not write it there (readCodex).
	CodexModel     string
	CodexSelecting []string
	// KeepClaudeMarketplace leaves the hepos marketplace where Claude Code
	// has it from: hep could not move it to ClaudeMarketplaceRepo.
	KeepClaudeMarketplace bool
	// ModelsUnlisted: the gateway's model listing could not be read, so the
	// models hep writes (ModelValue) stay as the previous install left them.
	ModelsUnlisted bool
	// ClaudeContextSet: the person's user settings or the project's shared ones
	// set Claude Code's context window, which a project install must not outrank.
	ClaudeContextSet bool
	// ClaudeCacheHour: the person agreed to Claude Code's one-hour prompt cache,
	// now or in the install before.
	ClaudeCacheHour bool
	// Warn receives what the person should know about the plan (nil: dropped).
	Warn func(text string)
}

func (in PlanInput) warn(text string) {
	if in.Warn != nil {
		in.Warn(text)
	}
}

// Harness is one coding harness hep can install into.
type Harness struct {
	// Plan is the hepos Gateway configuration; nil for a harness that takes no
	// hepos models from hep (see PluginModels and PluginOnly).
	Plan func(in PlanInput) ([]Item, error)
	// ID is the --harness value and the X-Harness-ID header.
	ID      string
	Name    string
	Binary  string
	Aliases []string
	// PluginModels: the hepos plugin brings the Gateway's models itself.
	// Without it and Plan, a harness runs only its own models.
	PluginModels bool
	// PluginOnly: hep installs the hepos plugin there and nothing else.
	PluginOnly bool
	// ModelsLater: hepos models are meant for a PluginOnly tool, but hep does not
	// set them up there yet. What an earlier build of hep wrote goes.
	ModelsLater bool
	// MinPlugin is the lowest version of a PluginOnly tool; zero for any.
	MinPlugin Version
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
			MinKey: Version{2, 1, 0}, MinLogin: Version{2, 1, 0},
			Plan: planOpenCode,
		},
		{
			ID: "pi", Name: "Pi", Binary: "pi",
			MinKey: Version{1, 5, 2}, MinLogin: Version{1, 5, 2},
			Plan: planPi,
		},
		{
			ID: "copilot", Name: "GitHub Copilot CLI", Binary: "copilot",
			// The oldest version checked to run apiKeyCommand from providers.json.
			MinKey: Version{1, 0, 129}, MinLogin: Version{1, 0, 129},
			Plan: planCopilot,
		},
		{
			ID: "grok", Name: "Grok Build", Binary: "grok",
			// The version checked with the plugin; 1.x is an earlier CLI.
			MinPlugin:  Version{2, 0, 25},
			PluginOnly: true, ModelsLater: true,
		},
		{ID: "antigravity", Name: "Antigravity", Binary: "agy", PluginOnly: true},
		{ID: "kiro", Name: "Kiro", Binary: "kiro-cli", PluginOnly: true},
		{ID: "cursor", Name: "Cursor CLI", Binary: "cursor-agent"},
		{ID: "hermes", Name: "Hermes Agent", Binary: "hermes", PluginModels: true},
		{ID: "openclaw", Name: "OpenClaw", Binary: "openclaw", PluginModels: true},
	}
}

// HarnessIDs lists every harness's ID for help and error texts.
func HarnessIDs() string {
	harnesses := Harnesses()
	ids := make([]string, len(harnesses))

	for i := range harnesses {
		ids[i] = harnesses[i].ID
	}

	return strings.Join(ids, ", ")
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
	args := []string{"gateway", "token", "--harness", harness, "--env", in.Profile.Name, "--auth", in.Auth}
	if in.Profile.realm != "" {
		args = append(args, "--realm", in.Profile.realm)
	}

	return args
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
			" has not been migrated to models.yml yet; run omp once so it migrates, then run hep install again")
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
	API           string `json:"api,omitempty"`
	BaseURL       string `json:"baseUrl,omitempty"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	ContextWindow int64  `json:"contextWindow,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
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

	return ClaudeUserSettings(in.Source, in.Home)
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
	// Direct is the value a direct session overrides it with.
	values := []struct {
		value, direct string
		path          []string
	}{
		{claudeHelper(in, hepLocations), "", []string{"apiKeyHelper"}},
		{in.Profile.Gateway, claudeAnthropicAPI, []string{"env", "ANTHROPIC_BASE_URL"}},
		{"X-Harness-ID: claude-code", "", []string{"env", "ANTHROPIC_CUSTOM_HEADERS"}},
		{"1", "0", []string{"env", "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY"}},
		// Under the 15-minute access token of login mode (helperCache).
		{strconv.FormatInt(helperCache.Milliseconds(), 10), "", []string{"env", "CLAUDE_CODE_API_KEY_HELPER_TTL_MS"}},
	}

	items := make([]Item, 0, len(values)+len(ClaudeAliases)+4)
	direct := claudeDirect{Env: make(map[string]string, len(values)+len(ClaudeAliases))}

	for _, v := range values {
		if err := direct.set(v.path, v.direct); err != nil {
			return nil, err
		}

		value, err := item(file, KindJSON, v.value, v.path...)
		if err != nil {
			return nil, err
		}

		items = append(items, value)
	}

	if !in.ModelsUnlisted {
		models, err := planClaudeModels(in, file)
		if err != nil {
			return nil, err
		}

		items = append(items, models...)
	}

	// The plugin is registered for the person (user settings), never for a
	// project install.
	if in.Scope == ScopeProject {
		return items, nil
	}

	plugin, err := planClaudePlugin(in, file)
	if err != nil {
		return nil, err
	}

	directItem, err := direct.item(file)
	if err != nil {
		return nil, err
	}

	return append(append(items, plugin...), directItem), nil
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
		{codexProviderKey, in.Profile.Provider},
		{codexWebSearchKey, codexWebSearchOff},
	}

	var items []Item

	if in.Auth == AuthLogin {
		if err := codexSignIn(in, provider); err != nil {
			return nil, err
		}
	} else {
		provider["auth"] = codexCommandAuth(in)
		catalog := filepath.Join(home, in.Profile.Provider+".models.json")

		catalogBody, err := codexCatalog(in.Models, in.CodexInstructions)
		if err != nil {
			return nil, err
		}

		items = append(items, Item{File: catalog, Kind: KindFile, Value: catalogBody, Mode: 0o644})
		selection = append(selection, []struct{ key, value string }{
			{codexModelKey, defaultModel(in.Models)},
			{"model_catalog_json", catalog},
		}...)
	}

	providerItem, err := item(config, KindTOMLTable, provider, "model_providers", in.Profile.Provider)
	if err != nil {
		return nil, err
	}

	items = append([]Item{providerItem}, items...)

	// The selection goes into config.toml (--make-default) or into a profile
	// file that `codex --profile <provider>` selects. Codex itself writes
	// settings into the profile it runs (its TUI state, /model), so hep
	// manages only its own keys there, not the whole file.
	file := codexProfileFile(home, in.Profile.Provider)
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

	// The profile inherits a `model` set in config.toml. Where hepos lacks
	// that one, it names the one Codex would start on without any; otherwise
	// Codex chooses from the live list of its own workspace.
	models := in.CodexCatalog.Models
	if in.Auth == AuthLogin && file != config && in.CodexModel != "" && len(models) > 0 &&
		!slices.Contains(models, in.CodexModel) {
		value, err := item(file, KindTOMLKey, models[0], codexModelKey)
		if err != nil {
			return nil, err
		}

		value.Yields = true
		items = append(items, value)
	}

	// Where Codex selected hepos itself, the settings that go with it are
	// missing. The person's own model there stays.
	for _, selecting := range in.CodexSelecting {
		if selecting == file {
			continue
		}

		for _, s := range selection {
			if s.key == codexProviderKey || s.key == codexModelKey {
				continue
			}

			value, err := item(selecting, KindTOMLKey, s.value, s.key)
			if err != nil {
				return nil, err
			}

			items = append(items, value)
		}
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
// port), older ones through hep's session (auth.command). Either way Codex
// reads the live model catalog from the gateway with that credential
// (model_catalog_url, same origin as base_url) and, without a `model`,
// starts on the catalog's first model. Over SSH or without a display, Codex
// 0.169 and later sign in with a device code when they have its endpoint.
func codexSignIn(in PlanInput, provider map[string]any) error {
	provider["model_catalog_url"] = in.Profile.API() + "/codex/models"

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

	if in.CodexDevice && CodexHasDeviceSignIn(in.Version) {
		oauth["device_authorization_url"] = in.Profile.Issuer + codexDevicePath
	}

	if in.CodexFileStore {
		// gateway_oauth.credentials_store arrived in Codex 0.167; 0.166
		// refuses the whole configuration with it.
		if in.Version.Less(codexFileStore) {
			return exit.New(exit.Blocked, "Codex "+in.Version.String()+" can keep its hepos sign-in only in the "+
				"OS credential store, which is unavailable; upgrade Codex to "+codexFileStore.String()+
				" or later, or install Codex with --auth key")
		}

		oauth["credentials_store"] = codexInFile
	}

	provider["gateway_oauth"] = oauth

	return nil
}

// codexInFile is the credentials_store that keeps Codex's sign-in in
// $CODEX_HOME/secrets/gateway_oauth.json.
const codexInFile = "file"

// codexFileStore is the first Codex with gateway_oauth.credentials_store.
var codexFileStore = Version{0, 167, 0}

// CodexCanStoreInFile reports whether Codex at version can keep its
// gateway sign-in in a file (gateway_oauth.credentials_store).
func CodexCanStoreInFile(version Version) bool { return !version.Less(codexFileStore) }

// codexEffectiveCatalog refuses a login-mode Codex plan whose files would
// still set model_catalog_json once applied (a person's own, one restoring
// would bring back, or one in the profile file): Codex reads that static
// catalog instead of the provider's model_catalog_url, and TOML cannot
// unset it in a profile.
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
				"the hepos Gateway catalog; remove it (or install Codex with --auth key) and re-run")
		}
	}

	return nil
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

type openCodeModel struct {
	Name  string        `json:"name"`
	Limit openCodeLimit `json:"limit"`
}

// outputLimit is the output limit OpenCode and Copilot CLI send; hepg's
// Standard plan refuses requests without one.
const outputLimit = 16384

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
		// OpenCode substitutes {env:…} and {file:…} in its raw configuration
		// text, so a name from the gateway never carries a brace.
		models[model.ID] = openCodeModel{
			Name:  openCodeBraces.Replace(model.Name),
			Limit: openCodeLimit{Context: model.ContextLength, Output: outputLimit},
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
