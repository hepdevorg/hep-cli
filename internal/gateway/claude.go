package gateway

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/edit"
)

// ClaudeAlias is a Claude Code model alias hep maps to a gateway model, and
// the env setting that maps it (code.claude.com/docs/en/model-config).
type ClaudeAlias struct {
	Alias    string
	Variable string
}

// ClaudeAliases are the aliases hep maps, "default" last: the model new
// sessions start on (ANTHROPIC_DEFAULT_MODEL, Claude Code 2.1.236 and later).
var ClaudeAliases = []ClaudeAlias{
	{"opus", "ANTHROPIC_DEFAULT_OPUS_MODEL"},
	{"sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL"},
	{"haiku", "ANTHROPIC_DEFAULT_HAIKU_MODEL"},
	{"default", "ANTHROPIC_DEFAULT_MODEL"},
}

// claudeContextVariable is the context window Claude Code assumes for models it
// does not recognise. For the ones it does it applies only while DISABLE_COMPACT
// is set (code.claude.com/docs/en/model-config, checked with 2.1.353).
const claudeContextVariable = "CLAUDE_CODE_MAX_CONTEXT_TOKENS"

// claudeMinContext is the smallest window hep takes from a listed model. In a
// smaller one Claude Code's own prompt, tools and reply leave no room to work,
// and the one setting would stop every other model too.
const claudeMinContext = 64_000

// claudeModelPicker is the user setting that lists /model's rows
// (Claude Code 2.1.242 and later; behavesAs 2.1.257). Claude Code ignores it
// in project and local settings.
const claudeModelPicker = "modelPicker"

// ClaudeMarketplace is the hepos plugin marketplace's name, and
// ClaudeMarketplaceRepo the GitHub repository it is added from.
const (
	ClaudeMarketplace     = "hepos"
	ClaudeMarketplaceRepo = "hepdevorg/hep-plugins"
)

// Package kinds of what a Claude Code install added through Claude Code's
// own commands; uninstall removes only these.
const (
	// PackageClaudeMarketplace is the hepos marketplace (Name "hepos").
	PackageClaudeMarketplace = "claude-marketplace"
	// PackageClaudePlugin is a hepos plugin (Name "hep@hepos").
	PackageClaudePlugin = "claude-plugin"
)

// ClaudeRegistration is what Claude Code knows of the hepos marketplace and
// its plugins, in its user settings and its plugin records.
type ClaudeRegistration struct {
	// declared and known are the marketplace's source in the user settings,
	// and where Claude Code added it from (nil without one).
	declared, known map[string]any
	// Plugins are the *@hepos plugins installed or enabled.
	Plugins []string
	// Installed are those of Plugins that are installed.
	Installed []string
	// Marketplace is whether the hepos marketplace is declared or added.
	Marketplace bool
}

// Added reports whether Claude Code has added the hepos marketplace, from
// wherever: settings can declare one it never added.
func (r ClaudeRegistration) Added() bool { return r.known != nil }

// Moved reports whether Claude Code has the hepos marketplace from
// ClaudeMarketplaceRepo.
func (r ClaudeRegistration) Moved() bool { return currentRepo(r.known) }

// Former reports whether the hepos marketplace is still declared or added
// from its former repository.
func (r ClaudeRegistration) Former() bool {
	return formerMarketplace(r.declared) || formerMarketplace(r.known)
}

// Own reports whether the hepos marketplace is the person's own: from another
// source (a fork, a local checkout), or kept at a tag or a commit.
func (r ClaudeRegistration) Own() bool { return ownClaudeMarketplace(r.declared, r.known) }

// Mismatched reports whether the settings' entry names another source than Claude
// Code added the marketplace from, in any form: it then loads no plugin of it,
// except from a local directory.
func (r ClaudeRegistration) Mismatched() bool {
	return r.declared != nil && r.known != nil && r.known["source"] != "directory" &&
		!reflect.DeepEqual(r.declared, r.known)
}

// ReadClaudeRegistration reads Claude Code's user settings and its records
// of added marketplaces and installed plugins (plugins/known_marketplaces.json,
// plugins/installed_plugins.json) in its configuration directory.
func ReadClaudeRegistration(source config.Source, home string) (ClaudeRegistration, error) {
	var registration ClaudeRegistration

	dir, err := claudeConfigDir(source, home)
	if err != nil {
		return registration, err
	}

	// Each file's member, as an object of keys (nil when absent).
	members := func(file string, path ...string) (map[string]any, error) {
		content, exists, _, err := readFile(filepath.Join(dir, file))
		if err != nil || !exists {
			return nil, err
		}

		raw, found, err := edit.JSONGet(content, path...)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", file, err)
		}

		var object map[string]any
		if found {
			if err = sonic.ConfigStd.Unmarshal(raw, &object); err != nil {
				return nil, fmt.Errorf("read %s: %w", file, err)
			}
		}

		return object, nil
	}

	marketplaces, err := members("settings.json", "extraKnownMarketplaces")
	if err != nil {
		return registration, err
	}

	enabled, err := members("settings.json", "enabledPlugins")
	if err != nil {
		return registration, err
	}

	known, err := members(filepath.Join("plugins", "known_marketplaces.json"), ClaudeMarketplace)
	if err != nil {
		return registration, err
	}

	installed, err := members(filepath.Join("plugins", "installed_plugins.json"), "plugins")
	if err != nil {
		return registration, err
	}

	entry, declared := marketplaces[ClaudeMarketplace]
	registration.Marketplace = declared || known != nil
	registration.declared = marketplaceSource(entry)
	registration.known = marketplaceSource(known)

	for id, on := range enabled {
		if on == true && strings.HasSuffix(id, "@"+ClaudeMarketplace) {
			registration.Plugins = append(registration.Plugins, id)
		}
	}

	for id := range installed {
		if !strings.HasSuffix(id, "@"+ClaudeMarketplace) {
			continue
		}

		registration.Installed = append(registration.Installed, id)

		if !slices.Contains(registration.Plugins, id) {
			registration.Plugins = append(registration.Plugins, id)
		}
	}

	slices.Sort(registration.Plugins)
	slices.Sort(registration.Installed)

	return registration, nil
}

// claudeSettingsPath is the settings file of a Claude Code install: the one
// holding its apiKeyHelper ("" when none does).
func claudeSettingsPath(install *Install) string {
	for path, record := range install.Files {
		if slices.ContainsFunc(record.Values, func(v ValueRecord) bool {
			return v.Kind == KindJSON && slices.Equal(v.Path, []string{"apiKeyHelper"})
		}) {
			return path
		}
	}

	return ""
}

// ClaudeProjectRoot is the project a --scope project install of Claude
// Code went into: the directory holding its .claude/settings.local.json.
func ClaudeProjectRoot(install *Install) (string, bool) {
	path := claudeSettingsPath(install)
	if install.Scope != ScopeProject || path == "" {
		return "", false
	}

	return filepath.Dir(filepath.Dir(path)), true
}

// ClaudeMarketplaceManaged reports whether install manages the hepos
// marketplace's entry in Claude Code's settings.
func ClaudeMarketplaceManaged(install *Install) bool {
	return managesMarketplace(install, func(ValueRecord) bool { return true })
}

// ClaudeMarketplaceDeclared reports whether that entry is hep's alone: the
// settings had none before.
func ClaudeMarketplaceDeclared(install *Install) bool {
	return managesMarketplace(install, func(v ValueRecord) bool { return v.Previous == nil })
}

func managesMarketplace(install *Install, match func(ValueRecord) bool) bool {
	for _, record := range install.Files {
		if slices.ContainsFunc(record.Values, func(v ValueRecord) bool {
			return v.Kind == KindJSON && slices.Equal(v.Path, []string{"extraKnownMarketplaces", ClaudeMarketplace}) &&
				match(v)
		}) {
			return true
		}
	}

	return false
}

// ClaudePlugin is the hepos plugin for profile in the hepos marketplace:
// hep@hepos for prod, hep-<env>@hepos otherwise.
func ClaudePlugin(profile Profile) string {
	name := "hep"
	if profile.Name != "prod" {
		name += "-" + profile.Name
	}

	return name + "@" + ClaudeMarketplace
}

// claudeConfigDir is Claude Code's configuration directory: CLAUDE_CONFIG_DIR,
// else ~/.claude.
func claudeConfigDir(source config.Source, home string) (string, error) {
	dir, err := dirVar(source, "CLAUDE_CONFIG_DIR")
	if err != nil || dir != "" {
		return dir, err
	}

	return filepath.Join(home, ".claude"), nil
}

// ClaudeUserSettings is Claude Code's user settings file.
func ClaudeUserSettings(source config.Source, home string) (string, error) {
	dir, err := claudeConfigDir(source, home)

	return filepath.Join(dir, "settings.json"), err
}

// claudeAnthropicAPI is Anthropic's own API, which Claude Code uses with
// the person's claude.ai login when no gateway is set.
const claudeAnthropicAPI = "https://api.anthropic.com"

// ClaudeDirectFile is the direct-session settings file next to the Claude
// Code user settings file settings.
func ClaudeDirectFile(settings string) string {
	return filepath.Join(filepath.Dir(settings), "hep-direct.settings.json")
}

// ClaudeDirectValue reports whether a managed value of a Claude Code install
// is its direct-session settings file, the only whole file it writes.
func ClaudeDirectValue(value ValueRecord) bool { return value.Kind == KindFile }

// claudeDirect is the direct-session settings (`hep claude --direct`).
// Passed to Claude Code with --settings, they outrank the user settings key
// by key, so the session runs on the person's own login and Anthropic's
// models. Claude Code 2.1.309 treats an empty apiKeyHelper as none, an
// empty env value as unset, and an empty modelPicker as no extra rows
// (hepdevorg/planning#359).
type claudeDirect struct {
	APIKeyHelper string            `json:"apiKeyHelper"`
	Env          map[string]string `json:"env"`
	ModelPicker  claudePicker      `json:"modelPicker"`
}

// set records value as the direct-session override of the setting at path.
func (d *claudeDirect) set(path []string, value string) error {
	switch {
	case slices.Equal(path, []string{"apiKeyHelper"}):
		d.APIKeyHelper = value
	case len(path) == 2 && path[0] == "env":
		d.Env[path[1]] = value
	default:
		return fmt.Errorf("claude-code: no direct-session override for %s", strings.Join(path, "."))
	}

	return nil
}

// item is d, with every alias mapping unset, as the direct-session file next
// to the user settings file settings.
func (d claudeDirect) item(settings string) (Item, error) {
	for _, alias := range ClaudeAliases {
		d.Env[alias.Variable] = ""
	}

	d.Env[claudeContextVariable] = ""
	d.ModelPicker.Options = []ClaudeRow{}

	body, err := sonic.ConfigStd.MarshalIndent(d, "", "  ")
	if err != nil {
		return Item{}, err
	}

	return Item{File: ClaudeDirectFile(settings), Kind: KindFile, Value: append(body, '\n'), Mode: 0o600}, nil
}

// ClaudeModelValue reports whether a managed value of a Claude Code install
// is one of its model settings: the picker rows, an alias mapping, the
// context window or the cache lifetime, which depends on who pays for them.
func ClaudeModelValue(value ValueRecord) bool {
	if value.Kind != KindJSON {
		return false
	}

	if len(value.Path) == 1 {
		return value.Path[0] == claudeModelPicker || value.Path[0] == claudeCacheSetting
	}

	return value.claudeContext() || len(value.Path) == 2 && value.Path[0] == "env" &&
		slices.ContainsFunc(ClaudeAliases, func(a ClaudeAlias) bool { return a.Variable == value.Path[1] })
}

// ClaudeRow is one modelPicker option.
type ClaudeRow struct {
	Model       string `json:"model"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`
	BehavesAs   string `json:"behavesAs,omitempty"`
}

type claudePicker struct {
	Options               []ClaudeRow `json:"options"`
	ReplaceBuiltInOptions bool        `json:"replaceBuiltInOptions"`
}

// ClaudeModels is Claude Code's model setup from a gateway listing: the
// gateway ID each alias maps to (by Variable; absent when the gateway lists
// no Claude model) and one picker row for every model. The rows take the place
// of Claude Code's own for the aliases, which show a model twice when two
// aliases share it, and one the gateway may not have (Fable).
type ClaudeModels struct {
	Mapped map[string]string
	Rows   []ClaudeRow
}

// claudeID is a Claude model ID read as its family and version.
type claudeID struct {
	family  string
	version []int
	date    int
}

// parseClaude reads a Claude model ID, with or without a provider prefix
// (anthropic/claude-opus-5.5, claude-3-5-sonnet-20241022). Eight-digit
// numbers are snapshot dates.
func parseClaude(id string) (claudeID, bool) {
	base := strings.ToLower(id[strings.LastIndexByte(id, '/')+1:])
	if !strings.HasPrefix(base, "claude-") {
		return claudeID{}, false
	}

	var parsed claudeID

	for _, token := range strings.FieldsFunc(base, func(r rune) bool { return strings.ContainsRune("-._:@", r) }) {
		switch token {
		case "opus", "sonnet", "haiku", "fable":
			if parsed.family == "" {
				parsed.family = token
			}

			continue
		}

		n, err := strconv.Atoi(token)
		if err != nil {
			continue
		}

		if len(token) == 8 {
			parsed.date = n
		} else {
			parsed.version = append(parsed.version, n)
		}
	}

	return parsed, parsed.family != ""
}

// newer reports whether a is a later release than b.
func (a claudeID) newer(b claudeID) bool {
	if c := slices.Compare(a.version, b.version); c != 0 {
		return c > 0
	}

	return a.date > b.date
}

// anthropicID is the Anthropic API ID of a gateway Claude model: its name
// without a provider prefix, with dashes for dots (claude-opus-5-5).
func anthropicID(id string) string {
	return strings.ReplaceAll(strings.ToLower(id[strings.LastIndexByte(id, '/')+1:]), ".", "-")
}

// claudeFallback is, per alias, the families whose newest gateway model it
// maps to, nearest first: an alias whose family the gateway lacks runs on
// the nearest Claude model it has, and the default follows Sonnet.
var claudeFallback = map[string][]string{
	"opus":    {"opus", "sonnet", "haiku"},
	"sonnet":  {"sonnet", "opus", "haiku"},
	"haiku":   {"haiku", "sonnet", "opus"},
	"default": {"sonnet", "opus", "haiku"},
}

// ClaudeSetup maps each alias to the newest gateway model of its family (of
// one release, the one served over Messages, then the shortest ID), or of
// the nearest family the gateway has (claudeFallback), and lists every model
// as a picker row labelled for the gateway.
func ClaudeSetup(models []Model, display string) ClaudeModels {
	setup := ClaudeModels{Mapped: map[string]string{}}
	best := map[string]claudeID{}
	bestModel := map[string]Model{}

	for _, model := range models {
		parsed, ok := parseClaude(model.ID)
		if !ok {
			continue
		}

		current, seen := best[parsed.family]

		switch {
		case !seen, parsed.newer(current):
		case current.newer(parsed), !preferred(model, bestModel[parsed.family]):
			continue
		}

		best[parsed.family], bestModel[parsed.family] = parsed, model
	}

	for _, alias := range ClaudeAliases {
		for _, family := range claudeFallback[alias.Alias] {
			if model, ok := bestModel[family]; ok {
				setup.Mapped[alias.Variable] = model.ID

				break
			}
		}
	}

	for _, model := range models {
		row := ClaudeRow{Model: model.ID, Label: model.Name, Description: display}
		if _, ok := parseClaude(model.ID); ok && anthropicID(model.ID) != model.ID {
			row.BehavesAs = anthropicID(model.ID)
		}

		setup.Rows = append(setup.Rows, row)
	}

	return setup
}

// ClaudeContext is the model whose context window Claude Code gets for every
// model it does not recognise: the smallest listed one of at least
// claudeMinContext that is not Claude; false without one.
func ClaudeContext(models []Model) (Model, bool) {
	var smallest Model

	for _, model := range models {
		if _, claude := parseClaude(model.ID); claude || model.ContextLength < claudeMinContext {
			continue
		}

		if smallest.ID == "" || model.ContextLength < smallest.ContextLength {
			smallest = model
		}
	}

	return smallest, smallest.ID != ""
}

// planClaudeContext is the context window of the models Claude Code does not
// recognise, unless the person set their own, or turned compaction off: then
// it would also shrink the Claude models' window.
func planClaudeContext(in PlanInput, file string) ([]Item, error) {
	model, ok := ClaudeContext(in.Models)
	if !ok || in.ClaudeContextSet {
		return nil, nil
	}

	// The nearest settings file that has the switch decides, then the
	// environment.
	files := []string{file}

	if in.Scope == ScopeProject {
		user, err := ClaudeUserSettings(in.Source, in.Home)
		if err != nil {
			return nil, err
		}

		files = append(files, claudeSharedSettings(in.Cwd), user)
	}

	compactOff := in.Source.Get("DISABLE_COMPACT")

	for _, settings := range files {
		value, found, err := claudeEnv(settings, "DISABLE_COMPACT")
		if err != nil {
			return nil, err
		}

		if found {
			compactOff = value

			break
		}
	}

	if slices.Contains([]string{"1", "true", "yes", "on"}, strings.ToLower(strings.TrimSpace(compactOff))) {
		in.warn("DISABLE_COMPACT is set, so " + claudeContextVariable + " would also shrink the context window of " +
			"Claude models; hep left it out of Claude Code's settings")

		return nil, nil
	}

	// Settings outrank the environment, so hep gives way to a value the person
	// exports. Inside Claude Code (CLAUDECODE) the environment can instead hold
	// what the settings said when the session started.
	current, inFile, err := claudeEnv(file, claudeContextVariable)
	if err != nil {
		return nil, err
	}

	if exported := in.Source.Get(claudeContextVariable); exported != "" && exported != current &&
		(!inFile || in.Source.Get("CLAUDECODE") == "") {
		return nil, nil
	}

	value, err := item(file, KindJSON, strconv.FormatInt(model.ContextLength, 10), "env", claudeContextVariable)

	return []Item{value}, err
}

// claudeSharedSettings is the settings file a project at root shares.
func claudeSharedSettings(root string) string {
	return filepath.Join(root, ".claude", "settings.json")
}

// claudeEnv is the env setting name in the Claude Code settings file.
func claudeEnv(file, name string) (value string, found bool, err error) {
	content, _, _, err := readFile(file)
	if err != nil {
		return "", false, err
	}

	raw, found, err := edit.JSONGet(content, "env", name)
	if err != nil {
		return "", false, layoutError(file, err)
	}

	if !found {
		return "", false, nil
	}

	// A value that is not a string is still one the person set.
	if sonic.ConfigStd.Unmarshal(raw, &value) != nil {
		value = string(raw)
	}

	return value, true, nil
}

// personalClaudeContext reports whether the settings file holds a context window
// no install of hep's manages.
func (m *Manifest) personalClaudeContext(file string) (bool, error) {
	_, found, err := claudeEnv(file, claudeContextVariable)
	if err != nil || !found {
		return false, err
	}

	for _, install := range m.Installs {
		record, _, err := previousRecord(install, file)
		if err != nil {
			return false, err
		}

		if record != nil && slices.ContainsFunc(record.Values, ValueRecord.claudeContext) {
			return false, nil
		}
	}

	return true, nil
}

// ManagesClaudeContext reports whether hep sets Claude Code's context window
// once the plan is applied.
func (p *HarnessPlan) ManagesClaudeContext() bool {
	for _, record := range p.records {
		if slices.ContainsFunc(record.Values, ValueRecord.claudeContext) {
			return true
		}
	}

	return false
}

// preferred reports whether a is preferred to b, two listings of one
// release: the one served over Messages, then the shorter, then the lower ID.
func preferred(a, b Model) bool {
	if wa, wb := messagesWire(a), messagesWire(b); wa != wb {
		return wa
	}

	if len(a.ID) != len(b.ID) {
		return len(a.ID) < len(b.ID)
	}

	return a.ID < b.ID
}

// planClaudeModels are the model settings of a Claude Code install into
// file: the alias mappings, the context window and, in user settings, the
// picker rows.
func planClaudeModels(in PlanInput, file string) ([]Item, error) {
	setup := ClaudeSetup(in.Models, in.Profile.Display)
	items := make([]Item, 0, len(ClaudeAliases)+2)

	for _, alias := range ClaudeAliases {
		id, ok := setup.Mapped[alias.Variable]
		if !ok {
			continue
		}

		value, err := item(file, KindJSON, id, "env", alias.Variable)
		if err != nil {
			return nil, err
		}

		items = append(items, value)
	}

	window, err := planClaudeContext(in, file)
	if err != nil {
		return nil, err
	}

	cache, err := planClaudeCache(in, file)
	if err != nil {
		return nil, err
	}

	items = append(append(items, window...), cache...)

	if in.Scope == ScopeProject || len(setup.Rows) == 0 {
		return items, nil
	}

	value, err := item(
		file,
		KindJSON,
		claudePicker{Options: setup.Rows, ReplaceBuiltInOptions: true},
		claudeModelPicker,
	)
	if err != nil {
		return nil, err
	}

	return append(items, value), nil
}

// planClaudePlugin registers the hepos marketplace (updated automatically)
// and enables the environment's plugin in Claude Code's user settings. While
// Claude Code still has the marketplace from its former repository, the
// entry has to name that one, or Claude Code stops loading the plugin; so it does
// in whichever form Claude Code has ClaudeMarketplaceRepo (a URL, a branch). For
// the same reason hep writes neither where the marketplace is the person's own.
func planClaudePlugin(in PlanInput, file string) ([]Item, error) {
	source := map[string]any{"source": "github", "repo": ClaudeMarketplaceRepo}

	content, _, _, err := readFile(file)
	if err != nil {
		return nil, err
	}

	declared, known, err := claudeMarketplaces(file, content)
	if err != nil {
		return nil, err
	}

	switch {
	case ownClaudeMarketplace(declared, known):
		return nil, nil
	case currentRepo(known) || in.KeepClaudeMarketplace && formerMarketplace(known):
		source = known
	}

	marketplace, err := item(file, KindJSON, claudeMarketplaceValue(source), claudeMarketplacePath...)
	if err != nil {
		return nil, err
	}

	enabled, err := item(file, KindJSON, true, "enabledPlugins", ClaudePlugin(in.Profile))
	if err != nil {
		return nil, err
	}

	return []Item{marketplace, enabled}, nil
}

// claudePluginValue reports whether a managed value of a Claude Code install
// registers the hepos plugin (planClaudePlugin).
func claudePluginValue(value ValueRecord) bool {
	return value.Kind == KindJSON && len(value.Path) == 2 &&
		(slices.Equal(value.Path, claudeMarketplacePath) || value.Path[0] == "enabledPlugins")
}

// ClaudeState is what a Claude Code install's settings file holds now.
type ClaudeState struct {
	// Mapped is the gateway model each alias maps to, by Variable.
	Mapped map[string]string
	// APIKeyHelper is the executable apiKeyHelper runs here ("" when unset,
	// or when it finds none).
	APIKeyHelper string
	// Registered is whether the hepos marketplace is declared, Enabled
	// whether plugin is turned on.
	Plugin     string
	Registered bool
	Enabled    bool
}

// ReadClaudeState reads the settings file of a Claude Code install of the
// person whose home directory is home.
func ReadClaudeState(install *Install, profile Profile, home string) (ClaudeState, error) {
	state := ClaudeState{Mapped: map[string]string{}, Plugin: ClaudePlugin(profile)}

	if path := claudeSettingsPath(install); path != "" {
		content, exists, _, err := readFile(path)
		if err != nil || !exists {
			return state, err
		}

		var helper string
		if raw, found, err := edit.JSONGet(content, "apiKeyHelper"); err == nil && found {
			if err = sonic.ConfigStd.Unmarshal(raw, &helper); err == nil {
				state.APIKeyHelper = helperTarget(helper, home)
			}
		}

		for _, alias := range ClaudeAliases {
			var id string
			if raw, found, err := edit.JSONGet(content, "env", alias.Variable); err == nil && found &&
				sonic.ConfigStd.Unmarshal(raw, &id) == nil {
				state.Mapped[alias.Variable] = id
			}
		}

		if _, state.Registered, err = edit.JSONGet(content, "extraKnownMarketplaces", ClaudeMarketplace); err != nil {
			return state, err
		}

		if raw, found, err := edit.JSONGet(content, "enabledPlugins", state.Plugin); err == nil && found {
			state.Enabled = string(raw) == "true"
		}
	}

	return state, nil
}

// helperPath is the executable of a shell command hep wrote: its first word,
// unquoted (ShellQuote quotes with single quotes).
func helperPath(command string) string {
	command = strings.TrimSpace(command)
	if rest, ok := strings.CutPrefix(command, "'"); ok {
		var path strings.Builder

		for {
			end := strings.IndexByte(rest, '\'')
			if end < 0 {
				return path.String() + rest
			}

			path.WriteString(rest[:end])
			rest = rest[end+1:]

			// '\'' is an escaped quote inside the quoted word.
			after, ok := strings.CutPrefix(rest, `\''`)
			if !ok {
				return path.String()
			}

			path.WriteByte('\'')

			rest = after
		}
	}

	if end := strings.IndexAny(command, " \t"); end >= 0 {
		return command[:end]
	}

	return command
}
