package gateway_test

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
			files: func(name, _, repo string) map[string]string {
				return map[string]string{
					".config/opencode/opencode.json": `{"plugins":["mine","` + openCodeTarget(name, repo) + `"]}`,
				}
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
				"git clone --depth 1 https://github.com/" + currentRepo + " <temporary directory>",
				"kiro-cli powers install <temporary directory>/kiro/$N",
			},
			former: []string{
				"git clone --depth 1 https://github.com/" + currentRepo + " <temporary directory>",
				"kiro-cli powers install <temporary directory>/kiro/$N",
			},
			removed: []string{"kiro-cli powers uninstall $N"},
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
					if got := plugin.Status(); got != want {
						t.Errorf("%s: status %+v, want %+v", state, got, want)
					}

					equalLines(t, state+" install", plugin.InstallCommands(), named(install))
					equalLines(t, state+" remove", plugin.RemoveCommands(), named(remove))
				}

				former, current := tool.files(name, "0.11.0", formerRepo), tool.files(name, "0.11.3", currentRepo)

				check("absent", nil, env, gateway.PluginStatus{Known: true}, tool.absent, nil)

				formerPlugin := pluginFor(t, nil, pluginHome(t, former), env, target)
				if got, want := formerPlugin.Status(),
					(gateway.PluginStatus{Known: true, Installed: true, Version: tool.version}); got != want {
					t.Errorf("former: status %+v, want %+v", got, want)
				}

				equalLines(t, "former install", formerPlugin.InstallCommands(), named(tool.former))

				version := tool.version
				if version != "" {
					version = "0.11.3"
				}

				check(
					"current",
					current,
					env,
					gateway.PluginStatus{
						Known:     true,
						Installed: true,
						Current:   true,
						Version:   version,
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
					"install": unreadable.Install, "remove": unreadable.Remove,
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

	config := pluginTools("prod")["codex"].files("hep", "0.11.3", currentRepo)
	config[".codex/config.toml"] += "[plugins.\"hep-qa@hepos\"]\nenabled = true\n"
	plugin = pluginFor(t, nil, pluginHome(t, config), "prod", "codex")
	equalLines(t, "remove", plugin.RemoveCommands(), []string{"codex plugin remove hep@hepos"})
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
		"claude-code": {"CLAUDE_CONFIG_DIR", "alt", ".claude/", "alt/"},
	} {
		files := map[string]string{}
		for path, content := range pluginTools("qa")[target].files("hep-qa", "0.11.3", currentRepo) {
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

		plugin := pluginFor(t, nil, home, "prod", "opencode")
		if got := plugin.Status(); !got.Installed || got.Current {
			t.Fatalf("status %+v", got)
		}

		failure := errors.New("offline")
		// OpenCode's write: a new file renamed over the link.
		err := plugin.Install(func(c gateway.PluginCommand) error {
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

	if err := plugin.Install(func(gateway.PluginCommand) error {
		settings := readHome(t, home, ".copilot/settings.json")
		for _, want := range []string{"// mine", `"dark"`, `"` + currentRepo + `"`, `"autoUpdate": true`} {
			if !strings.Contains(settings, want) {
				t.Errorf("no %s in %s", want, settings)
			}
		}

		writeHome(t, home, ".copilot/installed-plugins/hepos/hep/plugin.json", manifest("0.11.3", currentRepo))

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if !plugin.Status().Current {
		t.Error("not current")
	}
}

// Catches a tool that does nothing and exits 0 passing for a success, and a
// clone left behind.
func TestPluginChecksTheResult(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	source := config.Source{"TMPDIR": home}

	var clone string

	err := pluginFor(t, source, home, "qa", "kiro").Install(func(c gateway.PluginCommand) error {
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

	files := pluginTools("prod")["antigravity"].files("hep", "0.11.3", currentRepo)
	if err := pluginFor(t, nil, pluginHome(t, files), "prod", "antigravity").Remove(
		func(gateway.PluginCommand) error { return nil }); exit.CodeOf(err) != exit.Failure {
		t.Errorf("remove: %v", err)
	}
}

// Catches hep replacing a plugin the person has from a fork or a local
// checkout, and a removal that takes their marketplace along.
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
		remove []string
	}{
		"omp": {marketplace("omp:default"), "omp:default", []string{"omp plugin uninstall hep-qa@hepos"}},
		"omp work": {
			marketplace("omp:work"), "omp:work", []string{"omp --profile work plugin uninstall hep-qa@hepos"},
		},
		"omp link": {
			map[string]string{".omp/plugins/node_modules/@hepos/hep-qa-omp/package.json": manifest("1.0.0", fork)},
			"omp:default",
			[]string{"omp plugin uninstall @hepos/hep-qa-omp"},
		},
		"codex":       {marketplace("codex"), "codex", []string{"codex plugin remove hep-qa@hepos"}},
		"claude-code": {marketplace("claude-code"), "claude-code", nil},
		"copilot":     {marketplace("copilot"), "copilot", []string{"copilot plugin uninstall hep-qa@hepos"}},
		"copilot directory": {
			map[string]string{".copilot/settings.json": `{"extraKnownMarketplaces":{"hepos":{"source":{"source":"directory",` +
				`"path":"/src"}}},"enabledPlugins":{"hep-qa@hepos":true,"hep@hepos":false}}`},
			"copilot",
			[]string{"copilot plugin uninstall hep-qa@hepos"},
		},
		"copilot path": {
			map[string]string{".copilot/config.json": `{"installedPlugins":[{"name":"hep-qa","marketplace":""}]}`},
			"copilot",
			[]string{"copilot plugin uninstall hep-qa"},
		},
		"opencode": {marketplace("opencode"), "opencode", []string{
			"opencode plugin remove " + openCodeTarget("hep-qa", fork),
		}},
		"opencode path": {
			map[string]string{".config/opencode/opencode.json": `{"plugins":["/src/opencode/hep-qa"]}`},
			"opencode",
			[]string{"opencode plugin remove /src/opencode/hep-qa"},
		},
		"pi": {
			map[string]string{
				".pi/agent/settings.json":                            `{"packages":["git:github.com/` + fork + `@mine"]}`,
				".pi/agent/git/github.com/" + fork + "/package.json": `{"name":"@hepos/hep-qa-pi"}`,
			},
			"pi",
			[]string{"pi remove git:github.com/" + fork},
		},
		"pi path": {
			map[string]string{
				".pi/agent/settings.json":    `{"packages":["../../src/pi/hep-qa"]}`,
				"src/pi/hep-qa/package.json": `{"name":"@hepos/hep-qa-pi"}`,
			},
			"pi",
			[]string{"pi remove $HOME/src/pi/hep-qa"},
		},
		"antigravity": {
			pluginTools("qa")["antigravity"].files("hep-qa", "1.0.0", fork), "antigravity",
			[]string{"agy plugin uninstall hep-qa"},
		},
		"kiro": {
			pluginTools("qa")["kiro"].files("hep-qa", "1.0.0", fork), "kiro",
			[]string{"kiro-cli powers uninstall hep-qa"},
		},
	} {
		home := pluginHome(t, own.files)

		plugin := pluginFor(t, nil, home, "qa", own.target)
		if got := plugin.Status(); !got.Known || !got.Installed || !got.Current {
			t.Errorf("%s: status %+v", name, got)
		}

		equalLines(t, name+" install", plugin.InstallCommands(), nil)

		if err := plugin.Install(func(c gateway.PluginCommand) error {
			return errors.New("ran " + strings.Join(c.Args, " "))
		}); err != nil {
			t.Errorf("%s: %v", name, err)
		}

		for i := range own.remove {
			own.remove[i] = strings.ReplaceAll(own.remove[i], "$HOME", home)
		}

		equalLines(t, name+" remove", plugin.RemoveCommands(), own.remove)

		if got := pluginFor(t, nil, home, "prod", own.target).Status(); got.Installed || !got.Known {
			t.Errorf("%s: the other environment's status %+v", name, got)
		}
	}

	// The person's marketplace also serves the environment's plugin that is missing.
	plugin := pluginFor(t, nil, pluginHome(t, marketplace("codex")), "prod", "codex")
	equalLines(t, "from their marketplace", plugin.InstallCommands(), []string{"codex plugin add hep@hepos"})
}
