package gateway_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	formerRepo  = "hepdevorg/hep-plugin"
	currentRepo = "hepdevorg/hep-plugins"
)

// pluginHome is a throwaway home with files, by path in it.
func pluginHome(t *testing.T, files map[string]string) string {
	t.Helper()

	home := t.TempDir()
	for path, content := range files {
		writeHome(t, home, path, content)
	}

	return home
}

func writeHome(t *testing.T, home, path, content string) {
	t.Helper()

	path = filepath.Join(home, path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(strings.ReplaceAll(content, "$HOME", home)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readHome(t *testing.T, home, path string) string {
	t.Helper()

	content, err := os.ReadFile(filepath.Join(home, path)) //nolint:gosec // G304: a file of the test's own home.
	if err != nil {
		t.Fatal(err)
	}

	return string(content)
}

func pluginFor(t *testing.T, source config.Source, home, env, target string) *gateway.Plugin {
	t.Helper()

	profile, err := gateway.LookupProfile(env)
	if err != nil {
		t.Fatal(err)
	}

	id, ompProfile := gateway.ParseTarget(target)

	harness, ok := gateway.LookupHarness(id)
	if !ok {
		t.Fatalf("no harness %s", id)
	}

	full := config.Source{"HOME": home}
	maps.Copy(full, source)

	plugin, ok := gateway.PluginFor(full, home, profile, gateway.Detected{Harness: harness, Profile: ompProfile})
	if !ok {
		t.Fatalf("no plugin for %s", target)
	}

	return plugin
}

// installing is plugin's Install for the test's time.
func installing(t *testing.T, plugin *gateway.Plugin) func(func(gateway.PluginCommand) error) error {
	t.Helper()

	return func(run func(gateway.PluginCommand) error) error { return plugin.Install(t.Context(), run) }
}

// removing is plugin's Remove without what it kept.
func removing(plugin *gateway.Plugin) func(func(gateway.PluginCommand) error) error {
	return func(run func(gateway.PluginCommand) error) error {
		_, err := plugin.Remove(run, true)

		return err
	}
}

// withoutMarketplace is status but for the tool's marketplace, which not every
// tool has.
func withoutMarketplace(status gateway.PluginStatus) gateway.PluginStatus {
	status.Marketplace = false

	return status
}

// lines are commands as "NAME= program args".
func lines(commands []gateway.PluginCommand) []string {
	out := make([]string, len(commands))

	for i, c := range commands {
		words := make([]string, 0, len(c.Env)+len(c.Args))
		for _, name := range slices.Sorted(maps.Keys(c.Env)) {
			words = append(words, name+"="+c.Env[name])
		}

		out[i] = strings.Join(append(words, c.Args...), " ")
	}

	return out
}

func equalLines(t *testing.T, what string, got []gateway.PluginCommand, want []string) {
	t.Helper()

	if !slices.Equal(lines(got), want) {
		t.Errorf("%s:\n got %q\nwant %q", what, lines(got), want)
	}
}

// pluginTool is one tool's files with plugin name at version from repo, as the
// tools' own commands wrote them, and the commands for each state. $N is the
// plugin's name.
type pluginTool struct {
	files                   func(name, version, repo string) map[string]string
	record, version         string
	absent, former, removed []string
}

func manifest(version, repo string) string {
	return `{"version":"` + version + `","repository":"https://github.com/` + repo + `"}`
}

func ompFiles(root string) func(name, version, repo string) map[string]string {
	return func(name, version, repo string) map[string]string {
		dir := root + "/plugins/cache/plugins/hepos___" + name

		return map[string]string{
			root + "/marketplaces.json": `{"version":1,"marketplaces":[{"name":"hepos","sourceType":"github",` +
				`"sourceUri":"` + repo + `"}]}`,
			root + "/plugins/installed_plugins.json": `{"version":2,"plugins":{"` + name + `@hepos":[{"scope":"user",` +
				`"installPath":"$HOME/` + dir + `","version":"` + version + `"}]}}`,
			dir + "/package.json": manifest(version, repo),
		}
	}
}

func openCodeTarget(name, repo string) string {
	return "github:" + repo + "#main::path:opencode/" + name
}

// grokRecord is an entry of Grok's registry.json: of a repository, or of a
// directory without an address.
func grokRecord(name, version, address, subdir string) string {
	kind := `{"type":"Git","url":"` + address + `","commit":"b704bb1","subdir":"` + subdir + `"}`
	if address == "" {
		kind = `{"type":"Local","source_path":"/src/grok/` + name + `"}`
	}

	return `{"kind":` + kind + `,"path":"$HOME/.grok/installed-plugins/` + name + `","plugins":{"` + name +
		`":{"version":"` + version + `","subdir":"` + subdir + `"}}}`
}

func grokRegistry(records ...string) map[string]string {
	for i := range records {
		records[i] = `"r` + strconv.Itoa(i) + `":` + records[i]
	}

	return map[string]string{
		".grok/installed-plugins/registry.json": `{"version":1,"repos":{` + strings.Join(records, ",") + `}}`,
	}
}

// openCodeCopy is the directory OpenCode installed the plugin into at a time.
func openCodeCopy(name, at string) string {
	sum := sha256.Sum256([]byte(openCodeTarget(name, currentRepo)))

	return ".cache/opencode/npm/git-hep-plugins-" + hex.EncodeToString(sum[:6]) + "/" + at + "/node_modules/@hepos/" +
		name + "-opencode/"
}

func pluginTools(env string) map[string]pluginTool {
	pi, piRef := "git:github.com/", ""
	if env == "qa" {
		piRef = "@pi-qa"
	}

	return map[string]pluginTool{
		"omp:default": {
			files: ompFiles(".omp"), record: ".omp/plugins/installed_plugins.json", version: "0.11.0",
			absent: []string{"omp plugin marketplace add " + currentRepo, "omp plugin install $N@hepos"},
			former: []string{
				"omp plugin marketplace remove hepos", "omp plugin marketplace add " + currentRepo,
				"omp plugin upgrade $N@hepos",
			},
			removed: []string{"omp plugin uninstall $N@hepos", "omp plugin marketplace remove hepos"},
		},
		"omp:work": {
			files: ompFiles(".omp/profiles/work"), record: ".omp/profiles/work/marketplaces.json", version: "0.11.0",
			absent: []string{
				"omp --profile work plugin marketplace add " + currentRepo,
				"omp --profile work plugin install $N@hepos",
			},
			former: []string{
				"omp --profile work plugin marketplace remove hepos",
				"omp --profile work plugin marketplace add " + currentRepo,
				"omp --profile work plugin upgrade $N@hepos",
			},
			removed: []string{
				"omp --profile work plugin uninstall $N@hepos", "omp --profile work plugin marketplace remove hepos",
			},
		},
		"codex": {
			files: func(name, version, repo string) map[string]string {
				return map[string]string{
					".codex/config.toml": "model = \"mine\"\n[marketplaces.hepos]\nsource_type = \"git\"\nsource = " +
						"\"https://github.com/" + repo + ".git\"\n[plugins.\"" + name + "@hepos\"]\nenabled = true\n",
					".codex/plugins/cache/hepos/" + name + "/local/.codex-plugin/plugin.json": manifest(version, repo),
				}
			},
			record: ".codex/config.toml", version: "0.11.0",
			absent: []string{
				"codex plugin marketplace add " + currentRepo, "codex plugin add $N@hepos",
			},
			former: []string{
				"codex plugin marketplace remove hepos", "codex plugin marketplace add " + currentRepo,
				"codex plugin marketplace upgrade hepos",
			},
			removed: []string{"codex plugin remove $N@hepos", "codex plugin marketplace remove hepos"},
		},
		"opencode": {
			files: func(name, version, repo string) map[string]string {
				files := map[string]string{
					".config/opencode/opencode.json": `{"plugins":["mine","` + openCodeTarget(name, repo) + `"]}`,
				}
				if repo == currentRepo {
					files[openCodeCopy(name, "1798232961992")+"package.json"] = manifest(version, repo)
				}

				return files
			},
			record: ".config/opencode/opencode.json",
			absent: []string{"opencode plugin add " + openCodeTarget("$N", currentRepo)},
			former: []string{
				"opencode plugin add " + openCodeTarget("$N", currentRepo),
				"opencode plugin remove " + openCodeTarget("$N", formerRepo),
			},
			removed: []string{"opencode plugin remove " + openCodeTarget("$N", currentRepo)},
		},
		"pi": {
			files: func(_, version, repo string) map[string]string {
				return map[string]string{
					".pi/agent/settings.json":                            `{"packages":["npm:mine",{"source":"` + pi + repo + piRef + `"}]}`,
					".pi/agent/git/github.com/" + repo + "/package.json": manifest(version, repo),
				}
			},
			record: ".pi/agent/settings.json", version: "0.11.0",
			absent:  []string{"pi install " + pi + currentRepo + piRef},
			former:  []string{"pi install " + pi + currentRepo + piRef, "pi remove " + pi + formerRepo},
			removed: []string{"pi remove " + pi + currentRepo},
		},
		"copilot": {
			files: func(name, version, repo string) map[string]string {
				return map[string]string{
					".copilot/settings.json": `{"extraKnownMarketplaces":{"hepos":{"source":{"source":"github","repo":"` +
						repo + `"}}}}`,
					".copilot/config.json": "// This file is managed automatically.\n" +
						`{"installedPlugins":[{"name":"` + name + `","marketplace":"hepos"}]}`,
					".copilot/installed-plugins/hepos/" + name + "/plugin.json": manifest(version, repo),
				}
			},
			record: ".copilot/config.json", version: "0.11.0",
			absent: []string{
				"copilot plugin marketplace add " + currentRepo, "copilot plugin install $N@hepos",
			},
			former:  []string{"copilot plugin update $N@hepos"},
			removed: []string{"copilot plugin uninstall $N@hepos", "copilot plugin marketplace remove hepos"},
		},
		"antigravity": {
			files: func(name, version, repo string) map[string]string {
				return map[string]string{".gemini/config/plugins/" + name + "/plugin.json": manifest(version, repo)}
			},
			record: ".gemini/config/plugins/$N/plugin.json", version: "0.11.0",
			absent: []string{
				"agy plugin install https://github.com/" + currentRepo + "/tree/main/antigravity/$N",
			},
			former: []string{
				"agy plugin install https://github.com/" + currentRepo + "/tree/main/antigravity/$N",
			},
			removed: []string{"agy plugin uninstall $N"},
		},
		"kiro": {
			files: func(name, version, repo string) map[string]string {
				return map[string]string{
					".kiro/powers/installed.json":                     `{"installedPowers":[{"name":"` + name + `"}]}`,
					".kiro/powers/installed/" + name + "/plugin.json": manifest(version, repo),
				}
			},
			record: ".kiro/powers/installed.json", version: "0.11.0",
			absent: []string{
				"GIT_TERMINAL_PROMPT=0 git clone --quiet --depth 1 https://github.com/" + currentRepo + " <temporary directory>",
				"kiro-cli powers install <temporary directory>/kiro/$N",
			},
			former: []string{
				"GIT_TERMINAL_PROMPT=0 git clone --quiet --depth 1 https://github.com/" + currentRepo + " <temporary directory>",
				"kiro-cli powers install <temporary directory>/kiro/$N",
			},
			removed: []string{"kiro-cli powers uninstall $N"},
		},
		"grok": {
			files: func(name, version, repo string) map[string]string {
				return grokRegistry(grokRecord(name, version, "https://github.com/"+repo, "grok/"+name))
			},
			record: ".grok/installed-plugins/registry.json", version: "0.11.0",
			absent: []string{"grok plugin install " + currentRepo + "#grok/$N --trust"},
			former: []string{
				"grok plugin uninstall $N --confirm", "grok plugin install " + currentRepo + "#grok/$N --trust",
			},
			removed: []string{"grok plugin uninstall $N --confirm"},
		},
		"claude-code": {
			files: func(name, version, repo string) map[string]string {
				return map[string]string{
					".claude/settings.json": `{"enabledPlugins":{"` + name + `@hepos":true}}`,
					".claude/plugins/known_marketplaces.json": `{"hepos":{"source":{"source":"github","repo":"` + repo +
						`"}}}`,
					".claude/plugins/installed_plugins.json": `{"version":2,"plugins":{"` + name +
						`@hepos":[{"scope":"user","version":"` + version + `"}]}}`,
				}
			},
			record: ".claude/plugins/installed_plugins.json", version: "0.11.0",
		},
	}
}

// Catches a tool whose former or unreadable plugin passes for a current or an
// absent one, and commands that do not fit what the tool has.
func TestPluginStates(t *testing.T) {
	t.Parallel()

	for env, name := range map[string]string{"prod": "hep", "qa": "hep-qa"} {
		other := map[string]string{"prod": "qa", "qa": "prod"}[env]

		for target, tool := range pluginTools(env) {
			t.Run(env+" "+target, func(t *testing.T) {
				t.Parallel()

				named := func(list []string) []string {
					out := make([]string, len(list))
					for i, line := range list {
						out[i] = strings.ReplaceAll(line, "$N", name)
					}

					return out
				}

				check := func(state string, files map[string]string, env string, want gateway.PluginStatus,
					install, remove []string,
				) {
					t.Helper()

					plugin := pluginFor(t, nil, pluginHome(t, files), env, target)
					if got := withoutMarketplace(plugin.Status()); got != want {
						t.Errorf("%s: status %+v, want %+v", state, got, want)
					}

					equalLines(t, state+" install", plugin.InstallCommands(), named(install))
					equalLines(t, state+" remove", plugin.RemoveCommands(true), named(remove))
				}

				former, current := tool.files(name, "0.11.0", formerRepo), tool.files(name, "0.13.0", currentRepo)

				check("absent", nil, env, gateway.PluginStatus{Known: true}, tool.absent, nil)

				formerPlugin := pluginFor(t, nil, pluginHome(t, former), env, target)
				if got, want := withoutMarketplace(formerPlugin.Status()),
					(gateway.PluginStatus{Known: true, Installed: true, Version: tool.version}); got != want {
					t.Errorf("former: status %+v, want %+v", got, want)
				}

				equalLines(t, "former install", formerPlugin.InstallCommands(), named(tool.former))

				check(
					"current",
					current,
					env,
					gateway.PluginStatus{
						Known:     true,
						Installed: true,
						Current:   true,
						Version:   "0.13.0",
					},
					nil,
					tool.removed,
				)

				if got := pluginFor(
					t,
					nil,
					pluginHome(t, current),
					other,
					target,
				).Status(); got.Installed ||
					!got.Known {
					t.Errorf("the other environment's plugin: status %+v", got)
				}

				current[strings.ReplaceAll(tool.record, "$N", name)] = "{ a secret"
				check("unreadable", current, env, gateway.PluginStatus{}, nil, nil)

				unreadable := pluginFor(t, nil, pluginHome(t, current), env, target)
				for what, do := range map[string]func(func(gateway.PluginCommand) error) error{
					"install": installing(t, unreadable), "remove": removing(unreadable),
				} {
					err := do(func(c gateway.PluginCommand) error {
						t.Errorf("%s ran %v", what, c.Args)

						return nil
					})
					if exit.CodeOf(err) != exit.Blocked || strings.Contains(err.Error(), "a secret") {
						t.Errorf("unreadable %s: %v", what, err)
					}
				}
			})
		}
	}

	for _, id := range []string{"cursor", "hermes", "openclaw"} {
		harness, _ := gateway.LookupHarness(id)
		if _, ok := gateway.PluginFor(config.Source{}, "/", gateway.Profile{}, gateway.Detected{Harness: harness}); ok {
			t.Errorf("hep has a plugin for %s", id)
		}
	}
}

// Catches a move cut short after the marketplace passing for a finished one,
// and a removal that takes the marketplace from the other environment's plugin.
func TestPluginSharedMarketplace(t *testing.T) {
	t.Parallel()

	root := ".omp"
	files := ompFiles(root)("hep", "0.11.0", formerRepo)
	files[root+"/marketplaces.json"] = ompFiles(root)("hep", "", currentRepo)[root+"/marketplaces.json"]
	plugin := pluginFor(t, nil, pluginHome(t, files), "prod", "omp:default")

	if plugin.Status().Current {
		t.Error("the former plugin is current")
	}

	equalLines(t, "resumed move", plugin.InstallCommands(), []string{
		"omp plugin marketplace update hepos", "omp plugin upgrade hep@hepos",
	})

	config := pluginTools("prod")["codex"].files("hep", "0.13.0", currentRepo)
	config[".codex/config.toml"] += "[plugins.\"hep-qa@hepos\"]\nenabled = true\n"
	plugin = pluginFor(t, nil, pluginHome(t, config), "prod", "codex")
	equalLines(t, "remove", plugin.RemoveCommands(true), []string{"codex plugin remove hep@hepos"})
	plugin = pluginFor(t, nil, pluginHome(t, config), "qa", "codex")
	equalLines(t, "install beside", plugin.InstallCommands(), []string{
		"codex plugin marketplace upgrade hepos", "codex plugin add hep-qa@hepos",
	})
}

// Catches commands that reach the omp profile hep itself runs in, and Pi
// commands that reach omp's directory.
func TestPluginInsideOMP(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	source := config.Source{
		"OMP_PROFILE": "work", "PI_PROFILE": "work", "OMP_BASH_SESSION": "1", "PI_SESSION_ID": "1",
		"PI_CODING_AGENT_DIR": filepath.Join(home, ".omp/profiles/work/agent"),
	}

	equalLines(t, "omp", pluginFor(t, source, home, "prod", "omp:default").InstallCommands(), []string{
		"OMP_PROFILE= PI_CODING_AGENT_DIR= PI_PROFILE= omp plugin marketplace add " + currentRepo,
		"OMP_PROFILE= PI_CODING_AGENT_DIR= PI_PROFILE= omp plugin install hep@hepos",
	})
	equalLines(t, "Pi", pluginFor(t, source, home, "prod", "pi").InstallCommands(), []string{
		"PI_CODING_AGENT_DIR= PI_PROFILE= PI_SESSION_ID= pi install git:github.com/" + currentRepo,
	})

	own := config.Source{"PI_CODING_AGENT_DIR": filepath.Join(home, "mine")}
	equalLines(t, "Pi's own directory", pluginFor(t, own, home, "prod", "pi").InstallCommands(), []string{
		"pi install git:github.com/" + currentRepo,
	})
}

// Catches hep reading other directories than the tools do.
func TestPluginDirectories(t *testing.T) {
	t.Parallel()

	for target, move := range map[string]struct{ variable, value, from, to string }{
		"omp:default": {"XDG_DATA_HOME", "data", ".omp/", "data/omp/"},
		"omp:work":    {"XDG_DATA_HOME", "data", ".omp/profiles/work/", "data/omp/profiles/work/"},
		"codex":       {"CODEX_HOME", "alt", ".codex/", "alt/"},
		"opencode":    {"OPENCODE_CONFIG_DIR", "alt", ".config/opencode/", "alt/"},
		"pi":          {"PI_CODING_AGENT_DIR", "alt", ".pi/agent/", "alt/"},
		"copilot":     {"COPILOT_HOME", "alt", ".copilot/", "alt/"},
		"kiro":        {"KIRO_HOME", "alt", ".kiro/", "alt/"},
		"grok":        {"GROK_HOME", "alt", ".grok/", "alt/"},
		"claude-code": {"CLAUDE_CONFIG_DIR", "alt", ".claude/", "alt/"},
	} {
		files := map[string]string{}
		for path, content := range pluginTools("qa")[target].files("hep-qa", "0.13.0", currentRepo) {
			files[strings.Replace(path, move.from, move.to, 1)] = strings.ReplaceAll(content, move.from, move.to)
		}

		home := pluginHome(t, files)
		source := config.Source{move.variable: filepath.Join(home, move.value)}

		if got := pluginFor(t, source, home, "qa", target).Status(); !got.Current {
			t.Errorf("%s with %s: %+v", target, move.variable, got)
		}
	}
}

// Catches a link to opencode.json left replaced by a plain file, also after a
// command failed, and its target left without the new plugin.
func TestPluginKeepsOpenCodeLink(t *testing.T) {
	t.Parallel()

	const path, target = ".config/opencode/opencode.json", "dotfiles/oc.json"

	for _, failing := range []bool{false, true} {
		home := pluginHome(t, map[string]string{
			target: `{"plugins":["` + openCodeTarget("hep", formerRepo) + `"]}`, ".config/opencode/other": "",
		})
		if err := os.Symlink("../../"+target, filepath.Join(home, path)); err != nil {
			t.Fatal(err)
		}

		writeHome(t, home, openCodeCopy("hep", "1")+"package.json", manifest("0.13.0", currentRepo))

		plugin := pluginFor(t, nil, home, "prod", "opencode")
		if got := plugin.Status(); !got.Installed || got.Current {
			t.Fatalf("status %+v", got)
		}

		failure := errors.New("offline")
		// OpenCode's write: a new file renamed over the link.
		err := plugin.Install(t.Context(), func(c gateway.PluginCommand) error {
			plugins := `"` + openCodeTarget("hep", currentRepo) + `"`
			if c.Args[2] == "add" {
				plugins += `,"` + openCodeTarget("hep", formerRepo) + `"`
			} else if failing {
				return failure
			}

			writeHome(t, home, path+".new", `{"plugins":[`+plugins+`]}`)

			return os.Rename(filepath.Join(home, path+".new"), filepath.Join(home, path))
		})
		if failing != errors.Is(err, failure) || !failing && err != nil {
			t.Fatal(err)
		}

		if link, err := os.Readlink(filepath.Join(home, path)); err != nil || link != "../../"+target {
			t.Errorf("failing %v: the link is %q (%v)", failing, link, err)
		}

		if !strings.Contains(readHome(t, home, target), currentRepo) || plugin.Status().Current == failing {
			t.Errorf("failing %v: %s", failing, readHome(t, home, target))
		}
	}
}

// Catches a Copilot CLI update that still asks the former repository, and
// lost settings.
func TestPluginMovesCopilotMarketplace(t *testing.T) {
	t.Parallel()

	files := pluginTools("prod")["copilot"].files("hep", "0.11.0", formerRepo)
	files[".copilot/settings.json"] = `{ // mine
  "theme": "dark",
  "extraKnownMarketplaces": {"hepos": {"source": {"source": "github", "repo": "` + formerRepo + `"}, "autoUpdate": true}}
}`
	home := pluginHome(t, files)
	plugin := pluginFor(t, nil, home, "prod", "copilot")

	changes, err := plugin.InstallChanges()
	if err != nil || len(changes) != 1 {
		t.Fatalf("%d changes, %v", len(changes), err)
	}

	if diff := gateway.Diff(changes[0]); !strings.Contains(diff, "settings.json") ||
		!strings.Contains(diff, currentRepo) || strings.Contains(diff, "dark") {
		t.Errorf("the diff is\n%s", diff)
	}

	if err := plugin.Install(t.Context(), func(gateway.PluginCommand) error {
		settings := readHome(t, home, ".copilot/settings.json")
		for _, want := range []string{"// mine", `"dark"`, `"` + currentRepo + `"`, `"autoUpdate": true`} {
			if !strings.Contains(settings, want) {
				t.Errorf("no %s in %s", want, settings)
			}
		}

		writeHome(t, home, ".copilot/installed-plugins/hepos/hep/plugin.json", manifest("0.13.0", currentRepo))

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if !plugin.Status().Current {
		t.Error("not current")
	}

	if settings := readHome(t, home, ".copilot/settings.json"); settings != string(changes[0].After) {
		t.Errorf("shown was not what hep wrote:\n%s", settings)
	}

	if changes, err = plugin.InstallChanges(); err != nil || len(changes) != 0 {
		t.Errorf("%d changes left, %v", len(changes), err)
	}
}

// Catches a tool that does nothing and exits 0 passing for a success, and a
// clone left behind.
func TestPluginChecksTheResult(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	source := config.Source{"TMPDIR": home}

	var clone string

	err := pluginFor(t, source, home, "qa", "kiro").Install(t.Context(), func(c gateway.PluginCommand) error {
		if c.Args[0] == "git" {
			clone = c.Args[len(c.Args)-1]
			writeHome(t, clone, "kiro/hep-qa/plugin.json", "{}")
		} else if c.Args[3] != filepath.Join(clone, "kiro/hep-qa") {
			t.Errorf("installs %q", c.Args)
		}

		return nil
	})
	if exit.CodeOf(err) != exit.Failure || !strings.Contains(err.Error(), "#install") {
		t.Errorf("install: %v", err)
	}

	if _, err := os.Stat(clone); clone == "" || !os.IsNotExist(err) {
		t.Errorf("the clone %q is still there: %v", clone, err)
	}

	files := pluginTools("prod")["antigravity"].files("hep", "0.13.0", currentRepo)
	if err := removing(pluginFor(t, nil, pluginHome(t, files), "prod", "antigravity"))(
		func(gateway.PluginCommand) error { return nil }); exit.CodeOf(err) != exit.Failure {
		t.Errorf("remove: %v", err)
	}
}

// Catches hep replacing a plugin the person has from a fork or a local
// checkout, or removing it.
func TestPluginOwnSource(t *testing.T) {
	t.Parallel()

	const fork = "someone/hep-plugins"

	marketplace := func(target string) map[string]string {
		files := pluginTools("qa")[target].files("hep-qa", "0.11.3", fork)
		for path, content := range files {
			if strings.HasSuffix(path, "plugin.json") || strings.HasSuffix(path, "package.json") {
				files[path] = strings.ReplaceAll(content, fork, currentRepo)
			}
		}

		return files
	}

	for name, own := range map[string]struct {
		files  map[string]string
		target string
	}{
		"omp": {marketplace("omp:default"), "omp:default"},
		"omp work": {
			marketplace("omp:work"), "omp:work",
		},
		"omp link": {
			map[string]string{".omp/plugins/node_modules/@hepos/hep-qa-omp/package.json": manifest("1.0.0", fork)},
			"omp:default",
		},
		"codex":       {marketplace("codex"), "codex"},
		"claude-code": {marketplace("claude-code"), "claude-code"},
		"copilot":     {marketplace("copilot"), "copilot"},
		"copilot directory": {
			map[string]string{".copilot/settings.json": `{"extraKnownMarketplaces":{"hepos":{"source":{"source":"directory",` +
				`"path":"/src"}}},"enabledPlugins":{"hep-qa@hepos":true,"hep@hepos":false}}`},
			"copilot",
		},
		"copilot path": {
			map[string]string{".copilot/config.json": `{"installedPlugins":[{"name":"hep-qa","marketplace":""}]}`},
			"copilot",
		},
		"opencode": {marketplace("opencode"), "opencode"},
		"opencode path": {
			map[string]string{".config/opencode/opencode.json": `{"plugins":["/src/opencode/hep-qa"]}`},
			"opencode",
		},
		"pi": {
			map[string]string{
				".pi/agent/settings.json":                            `{"packages":["git:github.com/` + fork + `@mine"]}`,
				".pi/agent/git/github.com/" + fork + "/package.json": `{"name":"@hepos/hep-qa-pi"}`,
			},
			"pi",
		},
		"pi path": {
			map[string]string{
				".pi/agent/settings.json":    `{"packages":["../../src/pi/hep-qa"]}`,
				"src/pi/hep-qa/package.json": `{"name":"@hepos/hep-qa-pi"}`,
			},
			"pi",
		},
		"antigravity": {
			pluginTools("qa")["antigravity"].files("hep-qa", "1.0.0", fork), "antigravity",
		},
		"kiro": {
			pluginTools("qa")["kiro"].files("hep-qa", "1.0.0", fork), "kiro",
		},
		"grok": {pluginTools("qa")["grok"].files("hep-qa", "1.0.0", fork), "grok"},
		"grok path beside hepos's": {
			grokRegistry(grokRecord("hep-qa", "1.0.0", "", ""),
				grokRecord("hep-qa", "0.11.3", "https://github.com/"+currentRepo, "grok/hep-qa")), "grok",
		},
	} {
		home := pluginHome(t, own.files)

		plugin := pluginFor(t, nil, home, "qa", own.target)
		if got := plugin.Status(); !got.Known || !got.Installed || !got.Current || !got.Own {
			t.Errorf("%s: status %+v", name, got)
		}

		equalLines(t, name+" install", plugin.InstallCommands(), nil)

		if err := plugin.Install(t.Context(), func(c gateway.PluginCommand) error {
			return errors.New("ran " + strings.Join(c.Args, " "))
		}); err != nil {
			t.Errorf("%s: %v", name, err)
		}

		equalLines(t, name+" remove", plugin.RemoveCommands(true), nil)

		if kept, err := plugin.Remove(func(c gateway.PluginCommand) error {
			return errors.New("ran " + strings.Join(c.Args, " "))
		}, true); !kept || err != nil {
			t.Errorf("%s: kept %v, %v", name, kept, err)
		}

		if got := pluginFor(t, nil, home, "prod", own.target).Status(); got.Installed || !got.Known {
			t.Errorf("%s: the other environment's status %+v", name, got)
		}
	}

	// The person's marketplace also serves the environment's plugin that is missing.
	plugin := pluginFor(t, nil, pluginHome(t, marketplace("codex")), "prod", "codex")
	equalLines(t, "from their marketplace", plugin.InstallCommands(), []string{"codex plugin add hep@hepos"})
}

// Catches a removal that leaves hepos's package because the person has one of
// their own beside it, or takes theirs too.
func TestPluginRemovesOnlyItsOwn(t *testing.T) {
	t.Parallel()

	own := openCodeTarget("hep", "someone/hep-plugins")
	list := func(targets ...string) map[string]string {
		return map[string]string{
			".config/opencode/opencode.json": `{"plugins":["` + strings.Join(targets, `","`) + `"]}`,
		}
	}

	home := pluginHome(t, list(own, openCodeTarget("hep", currentRepo)))
	plugin := pluginFor(t, nil, home, "prod", "opencode")
	equalLines(t, "remove", plugin.RemoveCommands(true), []string{
		"opencode plugin remove " + openCodeTarget("hep", currentRepo),
	})

	kept, err := plugin.Remove(func(gateway.PluginCommand) error {
		for path, content := range list(own) {
			writeHome(t, home, path, content)
		}

		return nil
	}, true)
	if !kept || err != nil {
		t.Errorf("kept %v, %v", kept, err)
	}
}

// Catches hep taking another environment's plugin out of Pi, which has one per
// repository, without saying so.
func TestPluginReplacesInPi(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ has, installs, replaces string }{
		{"prod", "qa", "its hepos plugin for prod"}, {"qa", "prod", "its hepos plugin for qa"}, {"qa", "qa", ""},
	} {
		home := pluginHome(t, pluginTools(c.has)["pi"].files("", "0.13.0", currentRepo))
		if got := pluginFor(t, nil, home, c.installs, "pi").Status(); got.Replaces != c.replaces || !got.Known {
			t.Errorf("%s over %s: %+v", c.installs, c.has, got)
		}
	}
}

// Catches a marketplace that hep added and could not remove staying for good,
// and one the person added going with hep's plugin.
func TestPluginRemovesMarketplaceLater(t *testing.T) {
	t.Parallel()

	for target, tool := range pluginTools("prod") {
		last := len(tool.removed) - 1
		if last < 0 || !strings.HasSuffix(tool.removed[last], "marketplace remove hepos") {
			continue
		}

		files := tool.files("hep", "0.13.0", currentRepo)

		plugin := pluginFor(t, nil, pluginHome(t, files), "prod", target)
		if got := lines(plugin.RemoveCommands(false)); len(got) != last {
			t.Errorf("%s: the person's marketplace: %q", target, got)
		}

		// The plugin is gone; its marketplace is not.
		files[tool.record] = map[string]string{
			".omp/plugins/installed_plugins.json": `{"version":2,"plugins":{}}`,
			".copilot/config.json":                `{"installedPlugins":[]}`,
		}[tool.record]
		if target == "omp:work" {
			files = ompFiles(".omp/profiles/work")("hep", "", currentRepo)
			files[".omp/profiles/work/plugins/installed_plugins.json"] = `{"version":2,"plugins":{}}`
		}

		if target == "codex" {
			files[".codex/config.toml"] = "[marketplaces.hepos]\nsource = \"" + currentRepo + "\"\n"
		}

		plugin = pluginFor(t, nil, pluginHome(t, files), "prod", target)
		if got := plugin.Status(); got.Installed || !got.Marketplace {
			t.Fatalf("%s: status %+v", target, got)
		}

		equalLines(
			t,
			target+" again",
			plugin.RemoveCommands(true),
			[]string{strings.ReplaceAll(tool.removed[last], "$N", "hep")},
		)
		equalLines(t, target+" not hep's", plugin.RemoveCommands(false), nil)

		if _, err := plugin.Remove(
			func(gateway.PluginCommand) error { return nil },
			true,
		); exit.CodeOf(
			err,
		) != exit.Failure ||
			!strings.Contains(err.Error(), "marketplace") {
			t.Errorf("%s: %v", target, err)
		}
	}
}

// Catches a plugin loaded twice going unsaid, and credentials of an address
// being shown.
func TestPluginTwice(t *testing.T) {
	t.Parallel()

	copilot := pluginTools("prod")["copilot"].files("hep", "0.13.0", currentRepo)
	copilot[".copilot/config.json"] = `{"installedPlugins":[{"name":"hep","marketplace":"hepos"},` +
		`{"name":"hep","marketplace":""}]}`

	for target, twice := range map[string]struct {
		files map[string]string
		want  string
	}{
		"copilot": {copilot, "hep@hepos and a plugin hep installed without a marketplace"},
		"opencode": {
			map[string]string{".config/opencode/opencode.json": `{"plugins":["$HOME/src/opencode/hep","` +
				openCodeTarget("hep", currentRepo) + `","` + openCodeTarget("hep", formerRepo) + `"]}`},
			"~/src/opencode/hep and " + openCodeTarget("hep", currentRepo),
		},
		"pi": {map[string]string{
			".pi/agent/settings.json": `{"packages":["https://user:secret@git.example/x/fork","git:github.com/` +
				currentRepo + `"]}`,
			".pi/agent/git/git.example/x/fork/package.json": `{"name":"@hepos/hep-pi"}`,
		}, "https://git.example/x/fork and git:github.com/" + currentRepo},
	} {
		if got := pluginFor(t, nil, pluginHome(t, twice.files), "prod", target).Status(); got.Twice != twice.want {
			t.Errorf("%s: %q, want %q", target, got.Twice, twice.want)
		}
	}
}

const piClone = ".pi/agent/git/github.com/" + currentRepo

// Catches Pi installing on top of a clone that git was killed in, and hep
// deleting anything else.
func TestPluginClearsCutPiClone(t *testing.T) {
	t.Parallel()

	failure := errors.New("exit status 1")

	for name, c := range map[string]struct {
		files map[string]string
		link  string
		// gone is whether hep removes what is there; names whether an error
		// tells the person the folder.
		gone, names, blocked bool
	}{
		"cut while fetching": {files: map[string]string{piClone + "/.git/HEAD": ""}, gone: true},
		"cut while checking out": {files: map[string]string{
			piClone + "/.git/refs/remotes/origin/HEAD": "", piClone + "/.git/index.lock": "", piClone + "/README.md": "",
		}, gone: true},
		"finished": {files: map[string]string{piClone + "/.git/index": ""}, names: true},
		"no clone": {files: map[string]string{piClone + "/mine": ""}, names: true},
		"in use": {files: map[string]string{
			piClone + "/.git/HEAD": "", ".pi/agent/settings.json": `{"packages":["git:github.com/` + currentRepo + `@pi-qa"]}`,
		}},
		"linked": {
			files: map[string]string{"src/hep-plugins/.git/HEAD": "", ".pi/agent/git/github.com/x": ""},
			link:  "src", names: true, blocked: true,
		},
	} {
		home := pluginHome(t, c.files)
		if c.link != "" {
			if err := os.Symlink(filepath.Join(home, c.link), filepath.Join(home, filepath.Dir(piClone))); err != nil {
				t.Fatal(err)
			}
		}

		ran := false
		err := pluginFor(t, nil, home, "prod", "pi").Install(t.Context(), func(gateway.PluginCommand) error {
			ran = true

			if _, err := os.Stat(filepath.Join(home, piClone)); c.gone != os.IsNotExist(err) {
				t.Errorf("%s: before pi install: %v", name, err)
			}

			return failure
		})

		if ran == c.blocked || c.blocked != (exit.CodeOf(err) == exit.Blocked) ||
			!c.blocked && !errors.Is(err, failure) ||
			c.names != strings.Contains(err.Error(), filepath.Join(home, piClone)) {
			t.Errorf("%s: ran %v, %v", name, ran, err)
		}

		if _, err := os.Stat(filepath.Join(home, piClone)); c.gone != os.IsNotExist(err) {
			t.Errorf("%s: afterwards: %v", name, err)
		}
	}
}

// Catches hep calling an old plugin up to date, taking another command than the
// tool's own update, or updating the other environment's plugin along.
func TestPluginOutdated(t *testing.T) {
	t.Parallel()

	updates := map[string][]string{
		"omp:default": {"omp plugin marketplace update hepos", "omp plugin upgrade $N@hepos"},
		"omp:work": {
			"omp --profile work plugin marketplace update hepos", "omp --profile work plugin upgrade $N@hepos",
		},
		"claude-code": {"claude plugin marketplace update hepos", "claude plugin update $N@hepos"},
		"codex":       {"codex plugin marketplace upgrade hepos"},
		"opencode":    {"opencode plugin update " + openCodeTarget("$N", currentRepo)},
		"pi":          {"pi update git:github.com/" + currentRepo},
		"copilot":     {"copilot plugin update $N@hepos"},
		"antigravity": {"agy plugin install https://github.com/" + currentRepo + "/tree/main/antigravity/$N"},
		"kiro": {
			"GIT_TERMINAL_PROMPT=0 git clone --quiet --depth 1 https://github.com/" + currentRepo +
				" <temporary directory>",
			"kiro-cli powers install <temporary directory>/kiro/$N",
		},
		"grok": {"grok plugin update $N"},
	}

	for env, name := range map[string]string{"prod": "hep", "qa": "hep-qa"} {
		for target, tool := range pluginTools(env) {
			want := make([]string, len(updates[target]))
			for i, line := range updates[target] {
				want[i] = strings.ReplaceAll(line, "$N", name)
			}

			// Some QA packages tell no version before 0.13.0.
			for has, version := range map[string]string{"0.11.3": "0.11.3", "0.12.0-qa": "0.12.0", "": ""} {
				home := pluginHome(t, tool.files(name, has, currentRepo))
				plugin := pluginFor(t, nil, home, env, target)

				got := withoutMarketplace(plugin.Status())
				if got != (gateway.PluginStatus{Known: true, Installed: true, Outdated: true, Version: version}) {
					t.Errorf("%s %s at %q: %+v", env, target, has, got)
				}

				equalLines(t, env+" "+target, plugin.InstallCommands(), want)
			}

			home := pluginHome(t, tool.files(name, "0.13.0", currentRepo))

			for release, outdated := range map[string]bool{"": false, "v0.12.0": false, "v0.13.0": false, "v0.14.0": true} {
				plugin := pluginFor(t, nil, home, env, target)
				plugin.Want(release, release != "")

				if got := plugin.Status(); got.Outdated != outdated || got.Current == outdated {
					t.Errorf("%s %s with %q out: %+v", env, target, release, got)
				}
			}
		}
	}
}

// Catches a manifest that keeps its version, as QA's do, hiding what the
// package is.
func TestPluginVersionFile(t *testing.T) {
	t.Parallel()

	for target, file := range map[string]string{
		"omp:default": ".omp/plugins/cache/plugins/hepos___hep-qa/version",
		"codex":       ".codex/plugins/cache/hepos/hep-qa/local/version",
		"opencode":    openCodeCopy("hep-qa", "1798232961992") + "version",
		"pi":          piClone + "/version",
		"copilot":     ".copilot/installed-plugins/hepos/hep-qa/version",
		"antigravity": ".gemini/config/plugins/hep-qa/version",
		"kiro":        ".kiro/powers/installed/hep-qa/version",
		"grok":        ".grok/installed-plugins/hep-qa/grok/hep-qa/version",
	} {
		for content, want := range map[string]string{"0.13.0\n": "0.13.0", "not one\n": "0.11.3"} {
			files := pluginTools("qa")[target].files("hep-qa", "0.11.3", currentRepo)
			files[file] = content

			if got := pluginFor(t, nil, pluginHome(t, files), "qa", target).Status(); got.Version != want {
				t.Errorf("%s with %q: %+v", target, content, got)
			}
		}
	}

	claude := pluginTools("qa")["claude-code"].files("hep-qa", "0123456789ab", currentRepo)
	claude[".claude/plugins/installed_plugins.json"] = `{"plugins":{"hep-qa@hepos":[{"scope":"project"},` +
		`{"scope":"user","version":"0123456789ab","installPath":"$HOME/cache"}]}}`

	claude["cache/version"] = "0.13.0\n"
	if got := pluginFor(t, nil, pluginHome(t, claude), "qa", "claude-code").Status(); got.Version != "0.13.0" {
		t.Errorf("Claude Code: %+v", got)
	}

	// Prod's Pi package is the whole repository.
	pi := pluginTools("prod")["pi"].files("hep", "0.11.3", currentRepo)
	pi[piClone+"/pi/hep/version"], pi[piClone+"/pi/hep-qa/version"] = "0.13.0\n", "0.13.9\n"

	if got := pluginFor(t, nil, pluginHome(t, pi), "prod", "pi").Status(); got.Version != "0.13.0" {
		t.Errorf("Pi: %+v", got)
	}

	// OpenCode keeps the copies from before.
	opencode := pluginTools("prod")["opencode"].files("hep", "0.13.0", currentRepo)
	opencode[openCodeCopy("hep", "998232961992")+"package.json"] = manifest("0.11.3", currentRepo)

	if got := pluginFor(t, nil, pluginHome(t, opencode), "prod", "opencode").Status(); got.Version != "0.13.0" {
		t.Errorf("OpenCode: %+v", got)
	}
}

// Catches an update that changed nothing passing for one, and OpenCode's first
// refusal, before its service has loaded the plugin, for its last word.
func TestPluginUpdateIsChecked(t *testing.T) {
	t.Parallel()

	home := pluginHome(t, pluginTools("prod")["codex"].files("hep", "0.11.3", currentRepo))
	plugin := pluginFor(t, nil, home, "prod", "codex")

	err := plugin.Install(t.Context(), func(gateway.PluginCommand) error { return nil })
	if exit.CodeOf(err) != exit.Failure || !strings.Contains(err.Error(), "still has 0.11.3") {
		t.Errorf("unchanged: %v", err)
	}

	home = pluginHome(t, pluginTools("prod")["opencode"].files("hep", "0.11.3", currentRepo))
	plugin = pluginFor(t, nil, home, "prod", "opencode")
	tries := 0

	if err = plugin.Install(t.Context(), func(gateway.PluginCommand) error {
		if tries++; tries == 1 {
			return &gateway.CommandError{
				Err: errors.New("failed"), Output: "Error: Plugin is not configured: x\n    at cli.plugin.update\n",
			}
		}

		writeHome(t, home, openCodeCopy("hep", "1798232961993")+"package.json", manifest("0.13.0", currentRepo))

		return nil
	}); err != nil || tries != 2 {
		t.Errorf("after %d tries: %v", tries, err)
	}
}

// Catches a line for the person that a shell takes for something else, or that
// runs in the omp profile of their terminal.
func TestPluginByHand(t *testing.T) {
	t.Parallel()

	inside := config.Source{"OMP_PROFILE": "work"}

	for target, want := range map[string]string{
		"omp:default": "env -u OMP_PROFILE omp plugin marketplace update hepos && " +
			"env -u OMP_PROFILE omp plugin upgrade hep@hepos",
		"opencode": "opencode plugin update '" + openCodeTarget("hep", currentRepo) + "'",
		"kiro": "env GIT_TERMINAL_PROMPT=0 git clone --quiet --depth 1 https://github.com/" + currentRepo +
			" $PWD/hep-plugins && kiro-cli powers install $PWD/hep-plugins/kiro/hep",
	} {
		home := pluginHome(t, pluginTools("prod")[target].files("hep", "0.11.3", currentRepo))
		if got := pluginFor(t, inside, home, "prod", target).ByHand(); got != want {
			t.Errorf("%s:\n got %s\nwant %s", target, got, want)
		}
	}
}

// Catches OpenCode being asked for minutes when it cannot answer.
func TestPluginOpenCodeFailsAtOnce(t *testing.T) {
	t.Parallel()

	home := pluginHome(t, pluginTools("prod")["opencode"].files("hep", "0.11.3", currentRepo))
	failure := &gateway.CommandError{
		Err:    errors.New("failed"),
		Output: "Error: Failed to start server. Is port 1 in use?",
	}
	tries := 0

	if err := pluginFor(t, nil, home, "prod", "opencode").Install(t.Context(), func(gateway.PluginCommand) error {
		tries++

		return failure
	}); !errors.Is(err, failure) || tries != 1 {
		t.Errorf("after %d tries: %v", tries, err)
	}
}

// Catches a new install that ends on the version of an old marketplace copy, and
// a command's exit code deciding over what is installed.
func TestPluginEndsAtTheNewest(t *testing.T) {
	t.Parallel()

	tool := pluginTools("prod")["copilot"]
	home := pluginHome(t, map[string]string{
		".copilot/settings.json": tool.files("hep", "", currentRepo)[".copilot/settings.json"],
	})
	plugin := pluginFor(t, nil, home, "prod", "copilot")
	plugin.Want("v0.14.0", true)

	put := func(version string) {
		for path, content := range tool.files("hep", version, currentRepo) {
			writeHome(t, home, path, content)
		}
	}

	var ran []gateway.PluginCommand

	if err := plugin.Install(t.Context(), func(c gateway.PluginCommand) error {
		if ran = append(ran, c); c.Args[2] == "install" {
			put("0.13.0")

			return nil
		}

		put("0.14.0")

		return errors.New("exit status 1")
	}); err != nil || !plugin.Status().Current {
		t.Errorf("%v, %+v", err, plugin.Status())
	}

	equalLines(t, "commands", ran, []string{"copilot plugin install hep@hepos", "copilot plugin update hep@hepos"})

	put("0.13.0")

	if err := plugin.Install(
		t.Context(),
		func(gateway.PluginCommand) error { return nil },
	); exit.CodeOf(
		err,
	) != exit.Failure ||
		!strings.Contains(err.Error(), "still has 0.13.0, and 0.14.0 is out") {
		t.Errorf("unchanged: %v", err)
	}
}

// Catches a tool being blamed for a release that is not out.
func TestPluginNotPublishedYet(t *testing.T) {
	t.Parallel()

	for has, current := range map[string]bool{"0.12.0": true, "0.11.3": false, "": false} {
		home := pluginHome(t, pluginTools("qa")["codex"].files("hep-qa", has, currentRepo))
		plugin := pluginFor(t, nil, home, "qa", "codex")
		plugin.Want("v0.12.0", true)

		if got := plugin.Status(); got.Current != current {
			t.Errorf("%q: %+v", has, got)
		}

		ran := false
		err := plugin.Install(t.Context(), func(gateway.PluginCommand) error {
			ran = true

			return nil
		})

		// It cannot tell what a package without a version is, but it can update it.
		if ran == current || (err != nil) != (has == "0.11.3") {
			t.Errorf("%q: ran %v, %v", has, ran, err)
		}
	}

	// Nobody knows what is out: the minimum decides, and the message says so.
	home := pluginHome(t, pluginTools("prod")["codex"].files("hep", "0.12.0", currentRepo))
	plugin := pluginFor(t, nil, home, "prod", "codex")
	plugin.Want("v0.12.0", false)

	if err := plugin.Install(t.Context(), func(gateway.PluginCommand) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), "could not look up") {
		t.Errorf("without a lookup: %v", err)
	}
}

// Catches hep moving a plugin that the person keeps at a tag or a commit, or
// failing over it.
func TestPluginPinned(t *testing.T) {
	t.Parallel()

	const pin = "hep--v0.11.3"

	pi := func(ref, name string) map[string]string {
		return map[string]string{
			".pi/agent/settings.json": `{"packages":["git:github.com/` + currentRepo + "@" + ref + `"]}`,
			piClone + "/package.json": `{"name":"` + name + `","version":"0.11.3"}`,
		}
	}
	replace := func(target, old, with string) map[string]string {
		files := pluginTools("prod")[target].files("hep", "0.11.3", currentRepo)
		for path, content := range files {
			files[path] = strings.ReplaceAll(content, old, with)
		}

		return files
	}

	for name, c := range map[string]struct {
		files       map[string]string
		env, target string
		pin         string
	}{
		"Pi":           {pi(pin, "@hepos/hep-pi"), "prod", "pi", pin},
		"Pi QA":        {pi("0123456789abcdef", "@hepos/hep-qa-pi"), "qa", "pi", "0123456789abcdef"},
		"Pi's branch":  {pi("main", "@hepos/hep-pi"), "prod", "pi", ""},
		"Pi QA branch": {pi("pi-qa", "@hepos/hep-qa-pi"), "qa", "pi", ""},
		"OpenCode":     {replace("opencode", "#main", "#"+pin), "prod", "opencode", pin},
		"Codex": {
			replace("codex", "source_type = \"git\"\n", "source_type = \"git\"\nref = \""+pin+"\"\n"), "prod", "codex", pin,
		},
		"Claude Code": {
			replace("claude-code", `"repo":"`+currentRepo+`"`, `"repo":"`+currentRepo+`","ref":"`+pin+`"`), "prod",
			"claude-code", pin,
		},
		"Copilot CLI": {
			replace("copilot", `"repo":"`+currentRepo+`"`, `"repo":"`+currentRepo+`","ref":"`+pin+`"`), "prod", "copilot", pin,
		},
		"Grok Build": {replace("grok", `"commit"`, `"git_ref":"`+pin+`","commit"`), "prod", "grok", pin},
	} {
		plugin := pluginFor(t, nil, pluginHome(t, c.files), c.env, c.target)

		got := plugin.Status()
		if !got.Installed || got.Pin != c.pin || got.Current != (c.pin != "") || got.Outdated != (c.pin == "") {
			t.Errorf("%s: %+v", name, got)
		}

		if left := len(plugin.InstallCommands()) + len(plugin.RemoveCommands(true)); c.pin != "" && left != 0 {
			t.Errorf(
				"%s: hep would run %q, %q",
				name,
				lines(plugin.InstallCommands()),
				lines(plugin.RemoveCommands(true)),
			)
		}
	}

	// It is not the other environment's either.
	if got := pluginFor(t, nil, pluginHome(t, pi(pin, "@hepos/hep-pi")), "qa", "pi").Status(); got.Installed {
		t.Errorf("QA: %+v", got)
	}
}

// Catches hep taking Claude Code's plugin, or the repository itself, for the
// one of Grok Build, and commands that reach the marketplace Grok shares with
// Claude Code: removing it there breaks the plugin in Claude Code.
func TestPluginOfGrok(t *testing.T) {
	t.Parallel()

	const (
		install = "grok plugin install " + currentRepo + "#grok/hep --trust"
		remove  = "grok plugin uninstall hep --confirm"
	)

	market := func(subdir string) string {
		return `{"kind":{"type":"Local","source_path":"/h/.grok/marketplace-cache/df25/` + subdir + `"},` +
			`"plugins":{"hep":{"version":"0.13.0"}},"marketplace":{"source_url_or_path":"https://github.com/` + currentRepo +
			`.git","source_display_name":"hepos","plugin_subdir":"` + subdir + `"}}`
	}
	address := "https://github.com/" + currentRepo

	for name, c := range map[string]struct {
		files           map[string]string
		install, remove []string
	}{
		"the marketplace's": {grokRegistry(market("grok/hep")), nil, []string{remove}},
		"the repository":    {grokRegistry(grokRecord("hep", "0.13.0", address, "")), nil, []string{remove}},
		"Claude Code's":     {grokRegistry(market("plugins/hep")), []string{remove, install}, []string{remove}},
		"Copilot CLI's":     {grokRegistry(grokRecord("hep", "0.13.0", address, "copilot/hep")), []string{remove, install}, []string{remove}},
		"twice":             {grokRegistry(market("grok/hep"), grokRecord("hep", "0.13.0", address, "grok/hep")), nil, []string{remove, remove}},
		"none, but disabled": {
			map[string]string{".grok/config.toml": "[plugins]\ndisabled = [\"hep\"]\n"},
			[]string{install, "grok plugin enable hep"},
			nil,
		},
	} {
		plugin := pluginFor(t, nil, pluginHome(t, c.files), "prod", "grok")
		equalLines(t, name+" install", plugin.InstallCommands(), c.install)
		equalLines(t, name+" remove", plugin.RemoveCommands(true), c.remove)

		for _, line := range slices.Concat(lines(plugin.InstallCommands()), lines(plugin.RemoveCommands(true))) {
			if strings.Contains(line, "marketplace") {
				t.Errorf("%s: %s", name, line)
			}
		}
	}
}
