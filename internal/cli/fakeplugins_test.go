package cli_test

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/pelletier/go-toml/v2"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

// The fixture's tools keep the records of their plugins as the real ones do,
// so a command that succeeds without them is a command that did nothing.

const (
	pluginRepo   = "hepdevorg/hep-plugins"
	formerRepo   = "hepdevorg/hep-plugin"
	qaPlugin     = "hep-qa@hepos"
	fakeVersion  = "0.12.1"
	fakeManifest = `{"version":"` + fakeVersion + `","repository":"https://github.com/` + pluginRepo + `"}`
)

// putPackage writes a tool's copy of the plugin: its manifest at rel in dir and,
// as from 0.12.1 on, its release.
func (f *fixture) putPackage(dir, rel string) {
	release := cmp.Or(f.pluginVersion, fakeVersion)
	f.write(filepath.Join(dir, rel), strings.Replace(fakeManifest, fakeVersion, release, 1))

	if release != "0.11.3" && release != "0.12.0" {
		f.write(filepath.Join(dir, "version"), release+"\n")
	}
}

// actPlugin acts out a tool's plugin command.
func (f *fixture) actPlugin(name string, args []string) {
	f.t.Helper()

	// `env -u NAME … tool args`: what hep takes out of the environment.
	if name == "env" {
		for len(args) > 0 && !filepath.IsAbs(args[0]) {
			args = args[1:]
		}

		if len(args) == 0 {
			return
		}

		name, args = filepath.Base(args[0]), args[1:]
	}

	line := strings.Join(args, " ")

	if name == f.stuck {
		return
	}

	switch name {
	case "claude":
		f.actClaudePlugin(line)
	case "omp":
		f.actOMPPlugin(args)
	case "codex":
		f.actCodexPlugin(line)
	case "copilot":
		f.actCopilotPlugin(line)
	case "opencode":
		config := f.toolDir("OPENCODE_CONFIG_DIR", filepath.Join(f.toolDir("XDG_CONFIG_HOME", ".config"), "opencode"))
		f.actListPlugin(filepath.Join(config, "opencode.json"), "plugins", args, "plugin add", "plugin remove")
		f.putListed(name, args)
	case "pi":
		dir := ".pi/agent"
		if f.env["PI_PROFILE"] == "" {
			dir = f.toolDir("PI_CODING_AGENT_DIR", dir)
		}

		f.actListPlugin(filepath.Join(dir, "settings.json"), "packages", args, "install", "remove")
		f.putListed(name, args)
	case "grok":
		f.actGrokPlugin(args)
	case "git", "kiro-cli", "agy":
		f.actCopiedPlugin(name, args)
	}
}

// editJSON sets the member at path of the JSON file rel to value, or removes it
// (nil); a file left empty goes, as it would not have been there before.
func (f *fixture) editJSON(rel string, value any, path ...string) {
	f.t.Helper()

	content := []byte("{}\n")
	if f.exists(rel) {
		content = []byte(f.read(rel))
	}

	var err error

	if value == nil {
		content, err = edit.JSONDeletePrune(content, path...)
	} else {
		var raw []byte
		if raw, err = sonic.ConfigStd.Marshal(value); err == nil {
			content, err = edit.JSONSet(content, raw, path...)
		}
	}

	if err != nil {
		f.t.Fatal(err)
	}

	if text := strings.TrimSpace(string(content)); text == "" || text == "{}" {
		if err = os.Remove(f.path(rel)); err != nil && !os.IsNotExist(err) {
			f.t.Fatal(err)
		}

		return
	}

	f.write(rel, string(content))
}

// toolDir is the directory a tool keeps its files in, relative to home: the one
// the environment variable names, else rel.
func (f *fixture) toolDir(variable, rel string) string {
	if dir := f.env[variable]; dir != "" {
		return f.rel(dir)
	}

	return rel
}

func (f *fixture) rel(path string) string {
	f.t.Helper()

	rel, err := filepath.Rel(f.home, path)
	if err != nil {
		f.t.Fatal(err)
	}

	return rel
}

func githubSource(repo string) map[string]any {
	return map[string]any{"source": map[string]any{"source": "github", "repo": repo}}
}

func (f *fixture) remove(rel string) {
	f.t.Helper()

	if err := os.RemoveAll(f.path(rel)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) actClaudePlugin(line string) {
	dir := filepath.Join(f.toolDir("CLAUDE_CONFIG_DIR", ".claude"), "plugins")
	known, installed := filepath.Join(dir, "known_marketplaces.json"), filepath.Join(dir, "installed_plugins.json")

	if repo, ok := strings.CutPrefix(line, "plugin marketplace add "); ok {
		f.editJSON(known, githubSource(repo), "hepos")
	}

	if line == "plugin marketplace remove hepos" {
		f.remove(dir)
	}

	rest, ok := strings.CutPrefix(line, "plugin install ")
	if !ok {
		rest, ok = strings.CutPrefix(line, "plugin update ")
	}

	if ok {
		id, _, _ := strings.Cut(rest, " ")
		cache := filepath.Join(dir, "cache/hepos", strings.TrimSuffix(id, "@hepos"))
		f.putPackage(cache, ".claude-plugin/plugin.json")
		f.editJSON(installed, []any{map[string]any{
			"scope": "user", "version": cmp.Or(f.pluginVersion, fakeVersion), "installPath": f.path(cache),
		}}, "plugins", id)
	}

	if rest, ok := strings.CutPrefix(line, "plugin uninstall "); ok {
		id, _, _ := strings.Cut(rest, " ")
		f.editJSON(installed, nil, "plugins", id)
	}
}

func (f *fixture) actOMPPlugin(args []string) {
	profile := "default"
	if len(args) > 1 && args[0] == "--profile" {
		profile, args = args[1], args[2:]
	}

	// The plugins sit beside the agent directory, unless that is one of its own.
	root := ".omp"
	if dir := f.env["PI_CONFIG_DIR"]; dir != "" {
		root = dir
	}

	if profile != "default" {
		root = filepath.Join(root, "profiles", profile)
	}

	marketplaces, installed := filepath.Join(
		root,
		"marketplaces.json",
	), filepath.Join(
		root,
		"plugins",
		"installed_plugins.json",
	)
	id := args[len(args)-1]
	cache := filepath.Join(root, "plugins", "cache", strings.TrimSuffix(id, "@hepos"))

	switch strings.Join(args[:min(len(args), 3)], " ") {
	case "plugin marketplace add":
		f.editJSON(marketplaces, []any{map[string]any{"name": "hepos", "sourceUri": id}}, "marketplaces")
	case "plugin marketplace remove":
		f.remove(marketplaces)
	case "plugin install " + id, "plugin upgrade " + id:
		f.putPackage(cache, "package.json")
		f.editJSON(
			installed,
			[]any{map[string]any{"installPath": f.path(cache), "version": cmp.Or(f.pluginVersion, fakeVersion)}},
			"plugins",
			id,
		)
	case "plugin uninstall " + id:
		f.remove(cache)
		f.editJSON(installed, nil, "plugins", id)
	}
}

func (f *fixture) actCodexPlugin(line string) {
	home := f.toolDir("CODEX_HOME", ".codex")

	config := filepath.Join(home, "config.toml")

	var content []byte
	if f.exists(config) {
		content = []byte(f.read(config))
	}

	var err error

	set := func(value string, table ...string) {
		content, err = edit.TOMLSetTable(content, []byte(value), table...)
	}
	drop := func(table ...string) { content, err = edit.TOMLDeleteTable(content, table...) }

	switch {
	case strings.HasPrefix(line, "plugin marketplace add "):
		set(`{"source":"`+strings.TrimPrefix(line, "plugin marketplace add ")+`"}`, "marketplaces", "hepos")
	case line == "plugin marketplace remove hepos":
		drop("marketplaces", "hepos")
	case strings.HasPrefix(line, "plugin add "):
		id := strings.TrimPrefix(line, "plugin add ")
		set(`{"enabled":true}`, "plugins", id)
		f.putPackage(filepath.Join(home, "plugins/cache/hepos", strings.TrimSuffix(id, "@hepos"), "local"),
			".codex-plugin/plugin.json")
	case line == "plugin marketplace upgrade hepos":
		for _, name := range []string{"hep", "hep-qa"} {
			if cache := filepath.Join(home, "plugins/cache/hepos", name); f.exists(cache) {
				f.putPackage(filepath.Join(cache, "local"), ".codex-plugin/plugin.json")
			}
		}
	case strings.HasPrefix(line, "plugin remove "):
		id := strings.TrimPrefix(line, "plugin remove ")
		drop("plugins", id)
		f.remove(filepath.Join(home, "plugins/cache/hepos", strings.TrimSuffix(id, "@hepos")))
	default:
		return
	}

	if err != nil {
		f.t.Fatal(err)
	}

	if len(strings.TrimSpace(string(content))) == 0 {
		f.remove(config)
	} else {
		f.write(config, string(content))
	}
}

func (f *fixture) actCopilotPlugin(line string) {
	dir := f.toolDir("COPILOT_HOME", ".copilot")
	settings, config := filepath.Join(dir, "settings.json"), filepath.Join(dir, "config.json")

	switch {
	case strings.HasPrefix(line, "plugin marketplace add "):
		f.editJSON(settings, githubSource(strings.TrimPrefix(line, "plugin marketplace add ")),
			"extraKnownMarketplaces", "hepos")
	case line == "plugin marketplace remove hepos":
		f.editJSON(settings, nil, "extraKnownMarketplaces", "hepos")
	case strings.HasPrefix(line, "plugin install "), strings.HasPrefix(line, "plugin update "):
		name := strings.TrimSuffix(line[strings.LastIndexByte(line, ' ')+1:], "@hepos")
		f.editJSON(config, []any{map[string]any{"name": name, "marketplace": "hepos"}}, "installedPlugins")
		f.putPackage(filepath.Join(dir, "installed-plugins/hepos", name), "plugin.json")
	case strings.HasPrefix(line, "plugin uninstall "):
		f.editJSON(config, nil, "installedPlugins")
		f.remove(filepath.Join(dir, "installed-plugins"))
	}
}

// putListed is where OpenCode and Pi keep the package an install or update
// brought.
func (f *fixture) putListed(name string, args []string) {
	entry, verb := args[len(args)-1], args[len(args)-2]

	switch {
	case name == "pi" && slices.Contains([]string{"install", "update", "remove"}, verb):
		dir := ".pi/agent"
		if f.env["PI_PROFILE"] == "" {
			dir = f.toolDir("PI_CODING_AGENT_DIR", dir)
		}

		repo, _, _ := strings.Cut(strings.TrimPrefix(entry, "git:"), "@")
		if copied := filepath.Join(dir, "git", repo); verb == "remove" {
			f.remove(filepath.Join(dir, "git"))
		} else {
			f.putPackage(copied, "package.json")
		}
	case verb == "add" || verb == "update":
		sum := sha256.Sum256([]byte(entry))
		f.putPackage(filepath.Join(f.toolDir("XDG_CACHE_HOME", ".cache"), "opencode/npm",
			"git-hep-plugins-"+hex.EncodeToString(sum[:6]), "1/node_modules/@hepos",
			entry[strings.LastIndexByte(entry, '/')+1:]+"-opencode"), "package.json")
	}
}

// actListPlugin is OpenCode and Pi, which list their plugins in a JSON array.
func (f *fixture) actListPlugin(rel, key string, args []string, add, remove string) {
	entry, verb := args[len(args)-1], strings.Join(args[:len(args)-1], " ")

	var entries []string

	if f.exists(rel) {
		raw, found, err := edit.JSONGet([]byte(f.read(rel)), key)
		if err != nil || found && sonic.Unmarshal(raw, &entries) != nil {
			f.t.Fatalf("%s: %v", rel, err)
		}
	}

	switch verb {
	case add:
		entries = append(entries, entry)
	case remove:
		// Pi removes by repository, whatever the ref.
		entries = slices.DeleteFunc(
			entries,
			func(e string) bool { return e == entry || strings.HasPrefix(e, entry+"@") },
		)
	default:
		return
	}

	if len(entries) == 0 {
		f.editJSON(rel, nil, key)
	} else {
		f.editJSON(rel, entries, key)
	}
}

// actCopiedPlugin is Antigravity and Kiro, which copy the plugin.
func (f *fixture) actCopiedPlugin(name string, args []string) {
	last := args[len(args)-1]
	plugin := filepath.Base(last)

	switch {
	case name == "git":
		for _, name := range []string{"hep", "hep-qa"} {
			dir := filepath.Join(last, "kiro", name)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				f.t.Fatal(err)
			}
		}
	case name == "kiro-cli" && args[1] == "install":
		f.putPackage(filepath.Join(".kiro/powers/installed", plugin), "plugin.json")
		f.editJSON(".kiro/powers/installed.json", []any{map[string]any{"name": plugin}}, "installedPowers")
	case name == "kiro-cli":
		f.remove(".kiro/powers")
	case name == "agy" && args[1] == "install":
		f.putPackage(filepath.Join(".gemini/config/plugins", plugin), "plugin.json")
	case name == "agy":
		f.remove(filepath.Join(".gemini/config/plugins", plugin))
	}
}

// actGrokPlugin is Grok Build, which writes the whole of its configuration anew
// for a plugin it enables, without the comments and in its own layout, and
// leaves the plugin's name there when it removes one.
func (f *fixture) actGrokPlugin(args []string) {
	f.t.Helper()

	home := f.toolDir("GROK_HOME", ".grok")
	registry := filepath.Join(home, "installed-plugins", "registry.json")

	if args[0] != "plugin" {
		return
	}

	copied := func(name string) string { return filepath.Join(home, "installed-plugins", name+"-c4c275f4") }

	switch args[1] {
	case "uninstall":
		f.editJSON(registry, nil, "repos", args[2]+"-c4c275f4")
		f.remove(copied(args[2]))
	case "update":
		f.putPackage(filepath.Join(copied(args[2]), "grok", args[2]), "plugin.json")
	case "install":
		repo, subdir, _ := strings.Cut(args[2], "#")
		name := filepath.Base(subdir)
		f.putPackage(filepath.Join(copied(name), subdir), "plugin.json")

		f.editJSON(registry, map[string]any{
			"kind": map[string]any{"type": "Git", "url": "https://github.com/" + repo, "subdir": subdir},
			"path": f.path(copied(name)),
			"plugins": map[string]any{
				name: map[string]any{"subdir": subdir, "version": cmp.Or(f.pluginVersion, fakeVersion)},
			},
		}, "repos", name+"-c4c275f4")

		f.grokWrites(func(config map[string]any) {
			lists, _ := config["plugins"].(map[string]any) //nolint:errcheck // Without one there are none.
			if lists == nil {
				lists = map[string]any{}
			}

			enabled, _ := lists["enabled"].([]any) //nolint:errcheck // Without one there are none.
			if !slices.Contains(enabled, any(name)) {
				lists["enabled"] = append(enabled, name)
			}

			config["plugins"] = lists
		})
	default:
		f.t.Fatalf("grok %q", args)
	}
}

// grokWrites is Grok changing its configuration: it writes the whole file anew,
// without the comments and in its own layout.
func (f *fixture) grokWrites(change func(config map[string]any)) {
	f.t.Helper()

	file, config := filepath.Join(f.toolDir("GROK_HOME", ".grok"), "config.toml"), map[string]any{}
	if f.exists(file) {
		if err := toml.Unmarshal([]byte(f.read(file)), &config); err != nil {
			f.t.Fatal(err)
		}
	}

	change(config)

	body, err := toml.Marshal(config)
	if err != nil {
		f.t.Fatal(err)
	}

	// Unlike this package, Grok writes no header for a table with tables alone.
	f.write(file, regexp.MustCompile(`(?m)^\[\w+\]\n+(\[)`).ReplaceAllString(string(body), "$1"))
}
