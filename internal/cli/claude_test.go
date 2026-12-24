package cli_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/charmbracelet/x/ansi"
	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/edit"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// claudeModelList is a workspace with two releases of each Claude family
// (one also listed under a provider prefix), a Fable model and two models
// of other makers.
const claudeModelList = `{"data":[
 {"id":"claude-opus-5.5","display_name":"Claude Opus 5.5","members":["anthropic/claude-opus-5.5"]},
 {"id":"anthropic/claude-opus-5.5","model_slug":"claude-opus-5.5","owned_by":"anthropic",
  "supported_endpoint_types":["anthropic"]},
 {"id":"claude-opus-4-8","model_slug":null,"name":"Claude Opus 4.8","owned_by":"anthropic",
  "supported_endpoint_types":["anthropic"]},
 {"id":"anthropic/claude-sonnet-4.6","model_slug":null,"name":"Claude Sonnet 4.6","owned_by":"anthropic",
  "supported_endpoint_types":["anthropic"]},
 {"id":"claude-sonnet-5","model_slug":null,"name":"Claude Sonnet 5","owned_by":"anthropic",
  "supported_endpoint_types":["anthropic"]},
 {"id":"openrouter/anthropic/claude-sonnet-5","model_slug":null,"name":"Sonnet 5 (OpenRouter)",
  "owned_by":"openrouter","supported_endpoint_types":["openai"]},
 {"id":"claude-haiku-4-5-20251001","model_slug":null,"name":"Claude Haiku 4.5","owned_by":"anthropic"},
 {"id":"claude-haiku-5","model_slug":null,"name":"Claude Haiku 5","owned_by":"anthropic"},
 {"id":"claude-fable-1","model_slug":null,"name":"Claude Fable 1","owned_by":"anthropic"},
 {"id":"gpt-5.5","display_name":"GPT-5.5","members":["openai/gpt-5.5"]},
 {"id":"openai/gpt-5.5","model_slug":"gpt-5.5","owned_by":"openai","supported_endpoint_types":["openai"]},
 {"id":"local/qwen","model_slug":null,"name":"Qwen","supported_endpoint_types":["openai"]}
]}`

// claudeSettingsFile is Claude Code's user settings in the fixture.
const claudeSettingsFile = ".claude/settings.json"

type claudeUserSettings struct {
	Env         map[string]string `json:"env"`
	ModelPicker *struct {
		ReplaceBuiltInOptions *bool `json:"replaceBuiltInOptions"`
		Options               []struct {
			Model       string `json:"model"`
			Label       string `json:"label"`
			Description string `json:"description"`
			BehavesAs   string `json:"behavesAs"`
		} `json:"options"`
	} `json:"modelPicker"`
	Marketplaces map[string]any  `json:"extraKnownMarketplaces"`
	Enabled      map[string]bool `json:"enabledPlugins"`
	Helper       string          `json:"apiKeyHelper"`
}

func (f *fixture) claudeUserSettings() claudeUserSettings {
	f.t.Helper()

	var settings claudeUserSettings
	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(claudeSettingsFile)), &settings); err != nil {
		f.t.Fatal(err)
	}

	return settings
}

// listedIDs are the model IDs the fixture gateway lists now.
func (f *fixture) listedIDs() []string {
	f.t.Helper()

	var list struct {
		Data []struct {
			ID      string   `json:"id"`
			Slug    *string  `json:"model_slug"`
			Members []string `json:"members"`
		} `json:"data"`
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(f.models), &list); err != nil {
		f.t.Fatal(err)
	}

	var ids []string

	for _, entry := range list.Data {
		if entry.Members != nil || entry.Slug == nil {
			ids = append(ids, entry.ID)
		}
	}

	return ids
}

// checkClaudeModels requires the aliases mapped to the newest gateway
// model of each family, every mapping served, and one picker row for each
// other model.
func (f *fixture) checkClaudeModels(want map[string]string) {
	t := f.t
	t.Helper()

	settings := f.claudeUserSettings()
	listed := f.listedIDs()
	mapped := map[string]bool{}

	for _, alias := range gateway.ClaudeAliases {
		id := settings.Env[alias.Variable]
		if id != want[alias.Variable] {
			t.Errorf("%s = %q, want %q", alias.Variable, id, want[alias.Variable])
		}

		if id != "" && !slices.Contains(listed, id) {
			t.Errorf("%s maps to %q, which the gateway does not serve", alias.Variable, id)
		}

		mapped[id] = true
	}

	if _, ok := settings.Env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"]; ok {
		t.Error("hep wrote CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC, which turns plugin auto-update off")
	}

	picker := settings.ModelPicker
	if picker == nil || picker.ReplaceBuiltInOptions == nil || *picker.ReplaceBuiltInOptions {
		t.Fatalf("modelPicker must keep the built-in rows (replaceBuiltInOptions: false): %s",
			f.read(claudeSettingsFile))
	}

	var rows []string

	for _, row := range picker.Options {
		if slices.Contains(rows, row.Model) {
			t.Errorf("modelPicker lists %q twice", row.Model)
		}

		if mapped[row.Model] {
			t.Errorf("modelPicker lists %q, which an alias already maps", row.Model)
		}

		if row.Label == "" || row.Description == "" {
			t.Errorf("modelPicker row %q has no label or description", row.Model)
		}

		rows = append(rows, row.Model)
	}

	for _, id := range listed {
		if !mapped[id] && !slices.Contains(rows, id) {
			t.Errorf("modelPicker lacks the workspace model %q", id)
		}
	}
}

var claudeWant = map[string]string{
	"ANTHROPIC_DEFAULT_OPUS_MODEL":   "claude-opus-5.5",
	"ANTHROPIC_DEFAULT_SONNET_MODEL": "claude-sonnet-5",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL":  "claude-haiku-5",
	"ANTHROPIC_DEFAULT_MODEL":        "claude-sonnet-5",
}

// TestClaudeInstallSetsUpModelsAndPlugin: hep install maps Opus, Sonnet and
// Haiku and the default to the newest gateway Claude models, lists every
// other workspace model once in the picker (behavesAs for Claude ones),
// registers and installs the hepos plugin, and uninstall removes all of it.
func TestClaudeInstallSetsUpModelsAndPlugin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	f.write(claudeSettingsFile, "{\n  \"theme\": \"dark\",\n  \"enabledPlugins\": {\"mine@other\": true}\n}\n")
	before := f.snapshot()

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	f.checkClaudeModels(claudeWant)

	settings := f.claudeUserSettings()
	behaves := map[string]string{}

	for _, row := range settings.ModelPicker.Options {
		behaves[row.Model] = row.BehavesAs
	}

	wantBehaves := map[string]string{
		"anthropic/claude-sonnet-4.6": "claude-sonnet-4-6", "claude-opus-4-8": "",
		"openrouter/anthropic/claude-sonnet-5": "claude-sonnet-5", "claude-haiku-4-5-20251001": "",
		"claude-fable-1": "", "gpt-5.5": "", "local/qwen": "",
	}
	if !reflect.DeepEqual(behaves, wantBehaves) {
		t.Errorf("picker behavesAs = %v, want %v", behaves, wantBehaves)
	}

	wantMarketplace := map[string]any{
		"source": map[string]any{"source": "github", "repo": "hepdevorg/hep-plugins"}, "autoUpdate": true,
	}
	if !reflect.DeepEqual(settings.Marketplaces["hepos"], wantMarketplace) {
		t.Errorf("extraKnownMarketplaces.hepos = %v, want %v", settings.Marketplaces["hepos"], wantMarketplace)
	}

	if !settings.Enabled["hep-qa@hepos"] || !settings.Enabled["mine@other"] || settings.Enabled["hep@hepos"] {
		t.Errorf("enabledPlugins = %v, want hep-qa@hepos added to the person's own", settings.Enabled)
	}

	if !slices.Contains(*f.ran, "claude plugin install hep-qa@hepos --scope user") {
		t.Errorf("hep did not install the plugin with Claude Code: %q", *f.ran)
	}

	// Idempotent.
	snapshot := f.snapshot()
	if stdout, stderr, code := f.run("", "install", "gateway", "--auth", "key", "--yes", "--harness",
		"claude-code"); code != 0 || !strings.Contains(stdout, "up to date") {
		t.Fatalf("re-install = %d, %q, %q", code, stdout, stderr)
	}

	assertSame(t, snapshot, f.snapshot(), "re-install")

	if _, stderr, code := f.run("", "uninstall", "gateway", "--harness", "claude-code", "--yes",
		"--logout"); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, stderr)
	}

	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall")
}

// actAsClaude makes the fixture's claude change its user settings as Claude
// Code 2.1.309 does: it installs a plugin only from a marketplace it added,
// and adding one writes the marketplace's entry without autoUpdate.
func (f *fixture) actAsClaude(added bool) {
	f.onHarness = func(name string, args []string) error {
		if name != "claude" {
			return nil
		}

		body, err := os.ReadFile(f.path(claudeSettingsFile))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		if len(body) == 0 {
			body = []byte("{}\n")
		}

		switch command := strings.Join(args, " "); {
		case command == "plugin marketplace add hepdevorg/hep-plugins":
			added = true
			body, err = edit.JSONSet(body, []byte(`{"source":{"source":"github","repo":"hepdevorg/hep-plugins"}}`),
				"extraKnownMarketplaces", "hepos")
		case command == "plugin marketplace remove hepos":
			added = false
			body, err = edit.JSONDeletePrune(body, "extraKnownMarketplaces", "hepos")
		case strings.HasPrefix(command, "plugin install ") && strings.HasSuffix(command, " --scope user"):
			if !added {
				return errors.New("Plugin hep not found in marketplace hepos")
			}

			body, err = edit.JSONSet(body, []byte("true"), "enabledPlugins", args[2])
		case strings.HasPrefix(command, "plugin uninstall ") && strings.HasSuffix(command, " --scope user"):
			body, err = edit.JSONDeletePrune(body, "enabledPlugins", args[2])
		default:
			return nil
		}

		if err != nil {
			return err
		}

		settings := f.path(claudeSettingsFile)
		if err = os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
			return err
		}

		return os.WriteFile(settings, body, 0o600) //nolint:gosec // G703: the test's own file.
	}
}

// TestClaudePluginRegisteredBeforeSettings: hep adds the marketplace and
// installs the plugin with Claude Code's commands before it writes its own
// settings, so autoUpdate survives Claude Code's rewrite; a re-install runs
// Claude Code no more, and uninstall removes the plugin and the marketplace.
func TestClaudePluginRegisteredBeforeSettings(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	f.actAsClaude(false)
	f.write(claudeSettingsFile, "{\n  \"theme\": \"dark\",\n  \"enabledPlugins\": {\"mine@other\": true}\n}\n")

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 || strings.Contains(stderr, "failed") {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	want := []string{
		"claude plugin marketplace add hepdevorg/hep-plugins", "claude plugin install hep-qa@hepos --scope user",
	}
	if !reflect.DeepEqual(*f.ran, want) {
		t.Fatalf("claude ran %q, want %q", *f.ran, want)
	}

	settings := f.claudeUserSettings()
	if marketplace, ok := settings.Marketplaces["hepos"].(map[string]any); !ok || marketplace["autoUpdate"] != true ||
		!settings.Enabled["hep-qa@hepos"] || !settings.Enabled["mine@other"] {
		t.Fatalf("settings after install:\n%s", f.read(claudeSettingsFile))
	}

	snapshot := f.snapshot()

	if stdout, stderr, code := f.run("", "install", "gateway", "--auth", "key", "--yes", "--harness",
		"claude-code"); code != 0 || !strings.Contains(stdout, "up to date") || len(*f.ran) != len(want) {
		t.Fatalf("re-install = %d, %q, %q; claude ran %q", code, stdout, stderr, *f.ran)
	}

	assertSame(t, snapshot, f.snapshot(), "re-install")

	if _, stderr, code := f.run("", "uninstall", "gateway", "--harness", "claude-code", "--yes"); code != 0 ||
		strings.Contains(stderr, "failed") {
		t.Fatalf("uninstall: exit %d: %s", code, stderr)
	}

	want = append(want, "claude plugin uninstall hep-qa@hepos --scope user", "claude plugin marketplace remove hepos")
	if !reflect.DeepEqual(*f.ran, want) {
		t.Fatalf("claude ran %q, want %q", *f.ran, want)
	}

	settings = f.claudeUserSettings()
	if _, ok := settings.Marketplaces["hepos"]; ok || settings.Enabled["hep-qa@hepos"] ||
		!settings.Enabled["mine@other"] || !strings.Contains(f.read(claudeSettingsFile), `"theme": "dark"`) {
		t.Fatalf("settings after uninstall:\n%s", f.read(claudeSettingsFile))
	}
}

// TestClaudeUninstallKeepsPluginHepDidNotAdd: when the person added the
// marketplace and installed the plugin first (the plugin's own setup), hep
// records nothing it added, and uninstall leaves both as they were.
func TestClaudeUninstallKeepsPluginHepDidNotAdd(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	f.actAsClaude(true)
	f.write(claudeSettingsFile, `{"extraKnownMarketplaces": {"hepos": {"source": {"source": "github", "repo": `+
		`"hepdevorg/hep-plugins"}}}, "enabledPlugins": {"hep-qa@hepos": true}}`+"\n")

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	ran := len(*f.ran)

	if _, stderr, code := f.run("", "uninstall", "gateway", "--harness", "claude-code", "--yes"); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, stderr)
	}

	if len(*f.ran) != ran {
		t.Errorf("uninstall removed what the person had added: %q", (*f.ran)[ran:])
	}

	settings := f.claudeUserSettings()
	if _, ok := settings.Marketplaces["hepos"]; !ok || !settings.Enabled["hep-qa@hepos"] {
		t.Errorf("settings after uninstall:\n%s", f.read(claudeSettingsFile))
	}
}

// TestClaudeUninstallKeepsMarketplaceInUse: uninstall removes the plugin hep
// installed but keeps the marketplace hep added while the other
// environment's plugin is installed from it (removing a marketplace
// uninstalls its plugins).
func TestClaudeUninstallKeepsMarketplaceInUse(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	f.actAsClaude(false)
	f.write(".claude/plugins/installed_plugins.json",
		`{"version": 2, "plugins": {"hep@hepos": [{"scope": "user"}]}}`+"\n")

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	ran := len(*f.ran)

	_, stderr, code := f.run("", "uninstall", "gateway", "--harness", "claude-code", "--yes")
	if code != 0 || !strings.Contains(stderr, "kept the hepos marketplace") {
		t.Fatalf("uninstall: exit %d: %s", code, stderr)
	}

	if got, want := (*f.ran)[ran:], []string{"claude plugin uninstall hep-qa@hepos --scope user"}; !reflect.DeepEqual(
		got, want) {
		t.Errorf("uninstall ran %q, want %q", got, want)
	}
}

// TestClaudeUninstallKeepsKnownMarketplace: a marketplace Claude Code has
// added (plugins/known_marketplaces.json) but no settings declare is not
// hep's to remove.
func TestClaudeUninstallKeepsKnownMarketplace(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	f.actAsClaude(true)
	f.write(".claude/plugins/known_marketplaces.json", `{"hepos": {"source": {"source": "github", "repo": `+
		`"hepdevorg/hep-plugins"}, "installLocation": "/x"}}`+"\n")

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	ran := len(*f.ran)

	if _, stderr, code := f.run("", "uninstall", "gateway", "--harness", "claude-code", "--yes"); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, stderr)
	}

	if got, want := (*f.ran)[ran:], []string{"claude plugin uninstall hep-qa@hepos --scope user"}; !reflect.DeepEqual(
		got, want) {
		t.Errorf("uninstall ran %q, want %q", got, want)
	}
}

// TestClaudeReRegistrationKeepsRecord: registering the plugin again (after a
// project install restored the user settings, and the person uninstalled
// the plugin) adds to what hep recorded, so uninstall still removes the
// marketplace hep added first.
func TestClaudeReRegistrationKeepsRecord(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	f.actAsClaude(false)

	for _, args := range [][]string{
		{"install", "gateway", "--auth", "key", "--key-stdin", "--yes", "--harness", "claude-code"},
		{"install", "gateway", "--auth", "key", "--yes", "--harness", "claude-code", "--scope", "project"},
	} {
		if _, stderr, code := f.run(testKey, args...); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, stderr)
		}
	}

	if err := f.onHarness("claude", []string{"plugin", "uninstall", "hep-qa@hepos", "--scope", "user"}); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"install", "gateway", "--auth", "key", "--yes", "--harness", "claude-code"},
		{"uninstall", "gateway", "--harness", "claude-code", "--yes"},
	} {
		if _, stderr, code := f.run("", args...); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, stderr)
		}
	}

	if got := *f.ran; got[len(got)-1] != "claude plugin marketplace remove hepos" {
		t.Errorf("uninstall kept the marketplace hep added: claude ran %q", got)
	}
}

// TestClaudeModelsOnlyFollowsProject: a refresh of a project install
// writes that project's settings, from whatever directory it runs in.
func TestClaudeModelsOnlyFollowsProject(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code", "--scope", "project"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	f.models = strings.Replace(claudeModelList, `{"id":"local/qwen"`,
		`{"id":"claude-opus-6","model_slug":null,"name":"Claude Opus 6","owned_by":"anthropic"},{"id":"local/qwen"`, 1)
	f.cwd = "elsewhere"
	f.write("elsewhere/README", "another checkout\n")

	if stdout, stderr, code := f.run("", "install", "gateway", "--harness", "claude-code",
		"--models-only"); code != 0 {
		t.Fatalf("--models-only = %d, %q, %q", code, stdout, stderr)
	}

	if body := f.read("project/.claude/settings.local.json"); !strings.Contains(body,
		`"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-6"`) {
		t.Errorf("the project's settings were not refreshed:\n%s", body)
	}

	if f.exists("elsewhere/.claude") {
		t.Errorf("--models-only wrote into the directory it ran in: %s",
			f.read("elsewhere/.claude/settings.local.json"))
	}
}

// TestClaudeModelsOnlyBoundedBySignInLock: a login-mode refresh that would
// wait for another hep's work on the sign-in gives up within its budget and
// changes nothing.
func TestClaudeModelsOnlyBoundedBySignInLock(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	f.login()

	if _, stderr, code := f.run("", "install", "gateway", "--yes", "--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	// No cached token: the refresh must mint one, under the sign-in's lock.
	for name := range f.ring.secrets {
		if strings.HasPrefix(name, credentials.Service+"/session-qa.hep.dev-") &&
			!strings.HasSuffix(name, "-revoke") {
			delete(f.ring.secrets, name)
		}
	}

	lock, err := os.OpenFile(f.path(".local/state/hep/session/gateway/session-qa.hep.dev.lock"),
		os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	})

	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	snapshot := f.snapshot()
	start := time.Now()

	stdout, stderr, code := f.run("", "install", "gateway", "--harness", "claude-code", "--models-only")
	if elapsed := time.Since(start); code != 0 || elapsed > 10*time.Second ||
		!strings.Contains(stderr, "left as they were") {
		t.Fatalf("--models-only while the sign-in is locked = %d after %s, %q, %q", code, elapsed, stdout, stderr)
	}

	assertSame(t, snapshot, f.snapshot(), "--models-only while the sign-in is locked")
}

// TestHepmYesSkipsClaudeOnly: `hep install hepm --yes` on a machine whose
// only harness is Claude Code skips, as naming it does.
func TestHepmYesSkipsClaudeOnly(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	for _, name := range []string{"omp", "codex", "opencode", "pi"} {
		if err := os.Remove(f.path("bin/" + name)); err != nil {
			t.Fatal(err)
		}
	}

	if _, stderr, code := f.run("", "install", "hepm", "--yes"); code != 0 || !strings.Contains(stderr,
		"skipped") {
		t.Fatalf("install hepm --yes = %d, %q", code, stderr)
	}
}

// TestClaudeModelsOnlyChangesOnlyModels: --models-only follows the gateway's
// new listing in the model settings and leaves every other value, even one
// the person changed, as it is; with no gateway it changes nothing and
// succeeds.
func TestClaudeModelsOnlyChangesOnlyModels(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	// The person points Claude Code elsewhere and disables the plugin.
	edited := strings.NewReplacer(
		`"ANTHROPIC_CUSTOM_HEADERS": "X-Harness-ID: claude-code"`, `"ANTHROPIC_CUSTOM_HEADERS": "X-Mine: 1"`,
		`"hep-qa@hepos": true`, `"hep-qa@hepos": false`,
	).Replace(f.read(claudeSettingsFile))
	if edited == f.read(claudeSettingsFile) {
		t.Fatal("the edit changed nothing")
	}

	f.write(claudeSettingsFile, edited)

	f.models = strings.Replace(claudeModelList, `{"id":"local/qwen"`,
		`{"id":"claude-opus-6","model_slug":null,"name":"Claude Opus 6","owned_by":"anthropic"},`+
			`{"id":"local/qwen"`, 1)
	f.models = strings.Replace(
		f.models,
		`{"id":"gpt-5.5","display_name":"GPT-5.5","members":["openai/gpt-5.5"]},`,
		"",
		1,
	)

	ran := len(*f.ran)

	stdout, stderr, code := f.run("", "install", "gateway", "--harness", "claude-code", "--models-only")
	if code != 0 || !strings.Contains(stdout, "opus claude-opus-6") {
		t.Fatalf("--models-only = %d, %q, %q", code, stdout, stderr)
	}

	want := map[string]string{}
	for k, v := range claudeWant {
		want[k] = v
	}

	want["ANTHROPIC_DEFAULT_OPUS_MODEL"] = "claude-opus-6"
	f.checkClaudeModels(want)

	settings := f.claudeUserSettings()
	if settings.Env["ANTHROPIC_CUSTOM_HEADERS"] != "X-Mine: 1" || settings.Enabled["hep-qa@hepos"] {
		t.Errorf("--models-only changed a value that is not a model setting:\n%s", f.read(claudeSettingsFile))
	}

	if len(*f.ran) != ran {
		t.Errorf("--models-only ran a harness command: %q", (*f.ran)[ran:])
	}

	// The gateway is gone: nothing changes, and the refresh still succeeds.
	snapshot := f.snapshot()

	f.gateway.Close()

	if stdout, stderr, code = f.run("", "install", "gateway", "--harness", "claude-code", "--models-only"); code != 0 ||
		stdout != "" || !strings.Contains(stderr, "left as they were") {
		t.Fatalf("--models-only without a gateway = %d, %q, %q", code, stdout, stderr)
	}

	assertSame(t, snapshot, f.snapshot(), "--models-only without a gateway")
}

// TestClaudeLoginModels: in login mode the models come with hep's sign-in;
// installed before it, Claude Code keeps no model settings until a refresh
// after `hep login`.
func TestClaudeLoginModels(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList

	_, stderr, code := f.run("", "install", "gateway", "--yes", "--harness", "claude-code")
	if code != 0 || !strings.Contains(stderr, "--models-only") {
		t.Fatalf("install before signing in = %d, %q", code, stderr)
	}

	if strings.Contains(f.read(claudeSettingsFile), "ANTHROPIC_DEFAULT_") {
		t.Fatalf("models without a listing:\n%s", f.read(claudeSettingsFile))
	}

	f.login()

	if stdout, stderr, code := f.run("", "install", "gateway", "--harness", "claude-code",
		"--models-only"); code != 0 || !strings.Contains(stdout, "updated") {
		t.Fatalf("--models-only after login = %d, %q, %q", code, stdout, stderr)
	}

	f.checkClaudeModels(claudeWant)

	// A full re-install with the sign-in keeps them.
	snapshot := f.snapshot()

	if _, stderr, code = f.run("", "install", "gateway", "--yes", "--harness", "claude-code"); code != 0 {
		t.Fatalf("re-install = %d, %q", code, stderr)
	}

	assertSame(t, snapshot, f.snapshot(), "re-install")
}

// TestClaudeLoginModelsListedOnce: a login install lists the models again
// only when it signed in anew: a refused sign-in renewed in a terminal
// maps them, and a listing that fails under a working sign-in is tried and
// reported once.
func TestClaudeLoginModelsListedOnce(t *testing.T) {
	t.Parallel()

	const warning = "Claude Code's models were left as they were"

	f := newFixture(t)
	f.models = claudeModelList
	f.login()
	f.issuer.ended.Store(true)
	f.shift(time.Hour)
	f.terminal = true

	_, stderr, code := f.run("", "install", "gateway", "--yes", "--harness", "claude-code")
	if code != 0 || strings.Count(stderr, warning) != 1 || !strings.Contains(stderr, userCode) {
		t.Fatalf("install over a refused sign-in = %d, %q", code, stderr)
	}

	f.checkClaudeModels(claudeWant)

	g := newFixture(t)
	g.models = "not a model listing"
	g.login()

	_, stderr, code = g.run("", "install", "gateway", "--yes", "--harness", "claude-code")
	if code != 0 || strings.Count(stderr, warning) != 1 {
		t.Fatalf("install with a failing listing = %d, %q", code, stderr)
	}
}

// TestClaudeModelsOnlyNeedsClaudeInstall: a refresh names only Claude Code,
// keeps the install's own flags, and needs the install.
func TestClaudeModelsOnlyNeedsClaudeInstall(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	for _, tc := range []struct {
		args []string
		code exit.Code
	}{
		{[]string{"--harness", "omp", "--models-only"}, exit.Usage},
		{[]string{"--harness", "claude-code", "--models-only", "--auth", "key"}, exit.Usage},
		{[]string{"--harness", "claude-code", "--models-only"}, exit.NotFound},
	} {
		if _, stderr, code := f.run("", append([]string{"install", "gateway"}, tc.args...)...); code != int(tc.code) {
			t.Errorf("%v = %d, want %d: %s", tc.args, code, tc.code, stderr)
		}
	}
}

// TestClaudeInstallDropsHepm: Claude Code gets hepos MCP Gateway from the
// plugin, so installing the Gateway for it removes the stdio server an
// earlier hep added, and keeps it in other harnesses.
func TestClaudeInstallDropsHepm(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".claude.json", "{\n  \"numStartups\": 7\n}\n")

	// What an earlier hep installed: hepm in Claude Code and omp.
	service, err := gateway.NewService(f.source(), f.ring, f.self, f.home)
	if err != nil {
		t.Fatal(err)
	}

	service.Run = f.runHarness

	profile, err := gateway.LookupProfile("qa")
	if err != nil {
		t.Fatal(err)
	}

	var harnesses []gateway.Detected

	for _, d := range service.Detect(context.Background()) {
		switch d.ID {
		case "claude-code":
			harnesses = append(harnesses, d)
		case "omp":
			d.Profile = gateway.DefaultOMPProfile
			harnesses = append(harnesses, d)
		}
	}

	unlock, err := service.Lock()
	if err != nil {
		t.Fatal(err)
	}

	server := gateway.ServerFor(profile, "hepm")

	plan, err := service.PlanInstall(context.Background(), gateway.InstallRequest{
		Product: "hepm", Profile: profile, Auth: gateway.AuthKey, Harnesses: harnesses,
		Items: func(in gateway.PlanInput, d gateway.Detected) ([]gateway.Item, error) {
			return gateway.PlanMCPServer(in, d.ID, server)
		},
	})
	if err == nil {
		err = service.Apply(plan)
	}

	unlock()

	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(f.read(".claude.json"), `"hepm-qa"`) {
		t.Fatal("the earlier hepm install is missing")
	}

	_, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code")
	if code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	if got := f.read(".claude.json"); got != "{\n  \"numStartups\": 7\n}\n" {
		t.Errorf("hepm is still in Claude Code:\n%s", got)
	}

	if !strings.Contains(f.read(".omp/agent/mcp.json"), `"hepm-qa"`) {
		t.Error("removing hepm from Claude Code removed it from omp too")
	}

	stdout, _, _ := f.run("", "status", "--json")

	var status struct {
		Hepm struct {
			Installs []struct {
				Harness string `json:"harness"`
			} `json:"installs"`
		} `json:"hepm"`
	}
	if err := sonic.Unmarshal([]byte(stdout), &status); err != nil {
		t.Fatal(err)
	}

	for _, install := range status.Hepm.Installs {
		if install.Harness == "claude-code" {
			t.Errorf("hep status still lists hepm in Claude Code: %s", stdout)
		}
	}
}

// TestClaudeStatusReportsSetup: hep status --json reports, for Claude
// Code, the helper, the mapped models and whether the gateway still serves
// them, and the plugin's registration.
func TestClaudeStatusReportsSetup(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	// The workspace no longer serves the mapped Haiku.
	f.models = strings.Replace(claudeModelList, `{"id":"claude-haiku-5",`, `{"id":"claude-haiku-9",`, 1)

	stdout, stderr, code := f.run("", "status", "--json")
	if code != 0 {
		t.Fatalf("status = %d, %q", code, stderr)
	}

	var status struct {
		Gateway struct {
			Env      string `json:"env"`
			Installs []struct {
				Harness      string `json:"harness"`
				Auth         string `json:"auth"`
				Scope        string `json:"scope"`
				APIKeyHelper string `json:"api_key_helper"`
				MappedModels []struct {
					Served   *bool  `json:"served"`
					Alias    string `json:"alias"`
					Variable string `json:"variable"`
					Model    string `json:"model"`
				} `json:"mapped_models"`
				Plugin *struct {
					ID          string `json:"id"`
					Marketplace string `json:"marketplace"`
					Registered  bool   `json:"registered"`
					Enabled     bool   `json:"enabled"`
				} `json:"plugin"`
			} `json:"installs"`
		} `json:"gateway"`
	}
	if err := sonic.Unmarshal([]byte(stdout), &status); err != nil {
		t.Fatal(err)
	}

	if status.Gateway.Env != "qa" || len(status.Gateway.Installs) != 1 {
		t.Fatalf("status = %s", stdout)
	}

	entry := status.Gateway.Installs[0]
	if entry.Harness != "claude-code" || entry.Auth != "key" || entry.Scope != "user" ||
		entry.APIKeyHelper != f.self {
		t.Errorf("Claude Code entry = %+v, want key auth, user scope and helper %s", entry, f.self)
	}

	served := map[string]bool{}

	for _, mapped := range entry.MappedModels {
		if mapped.Served == nil {
			t.Fatalf("%s has no served check: %s", mapped.Alias, stdout)
		}

		served[mapped.Alias+"="+mapped.Model] = *mapped.Served
	}

	wantServed := map[string]bool{
		"opus=claude-opus-5.5": true, "sonnet=claude-sonnet-5": true, "haiku=claude-haiku-5": false,
		"default=claude-sonnet-5": true,
	}
	if !reflect.DeepEqual(served, wantServed) {
		t.Errorf("mapped models = %v, want %v", served, wantServed)
	}

	if p := entry.Plugin; p == nil || p.ID != "hep-qa@hepos" || p.Marketplace != "hepos" || !p.Registered ||
		!p.Enabled {
		t.Errorf("plugin = %+v, want hep-qa@hepos registered and enabled", entry.Plugin)
	}
}

// TestClaudeProjectScopeKeepsPersonSettings: a project install maps the
// aliases in the project's local settings but writes no picker rows (Claude
// Code ignores them there) and registers no plugin for the person.
func TestClaudeProjectScopeKeepsPersonSettings(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code", "--scope", "project"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	body := f.read("project/.claude/settings.local.json")
	if !strings.Contains(body, `"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5.5"`) ||
		strings.Contains(body, "modelPicker") || strings.Contains(body, "hepos") {
		t.Errorf("project settings:\n%s", body)
	}

	if f.exists(claudeSettingsFile) || slices.ContainsFunc(*f.ran, func(c string) bool {
		return strings.Contains(c, "plugin install")
	}) {
		t.Error("a project install set up the plugin for the person")
	}
}

// TestClaudeInstallOffersBrain: in a terminal, in a Git checkout without
// .brain.yaml, the install asks to set up Brain, offers the scopes Brain
// resolves for the checkout, and writes the picked ones (personal ones to
// the gitignored personal file) before syncing; without a terminal it asks
// nothing.
func TestClaudeInstallOffersBrain(t *testing.T) {
	t.Parallel()

	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("the Brain checkout commands need git: ", err)
	}

	f := newFixture(t)

	if err = os.Symlink(git, f.path("bin/git")); err != nil {
		t.Fatal(err)
	}

	brain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+brainFixtureKey {
			t.Error("Brain got another credential")
		}

		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/v1/scopes" {
			fmt.Fprint(w, `{"scopes":[{"id":"1","path":"/company"},{"id":"2","path":"/projects/repo"}]}`)

			return
		}

		if r.URL.Path == "/v1/resolve" {
			fmt.Fprint(w, `{"chain":["/company","/teams/payments","/projects/repo","/people/self"],`+
				`"resolution_etag":"abc"}`)

			return
		}

		fmt.Fprint(w, `{"resolution_etag":"fresh","agents_md":"shared","files":[],"rules":[]}`)
	}))
	t.Cleanup(brain.Close)

	f.brainURL, f.env = brain.URL, map[string]string{"HEP_BRAIN_API_KEY": brainFixtureKey}
	f.cwd = "repo/src"
	f.write("repo/.git/HEAD", "ref: refs/heads/main\n")
	f.write("repo/.git/config", "")
	f.write("repo/src/main.go", "package main\n")

	for _, dir := range []string{"repo/.git/objects", "repo/.git/refs"} {
		if err = os.MkdirAll(f.path(dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	if f.exists("repo/.brain.yaml") {
		t.Fatal("a non-interactive install set up Brain")
	}

	// In the terminal UI, Ctrl+C at the scope picker interrupts the install,
	// reported once and without setting up Brain.
	term := f.openTTY()
	done := term.start(f, "install", "gateway", "--auth", "key", "--harness", "claude-code")
	term.expect("Initialize hep brain in")
	term.expect("Never in this repository")
	term.keys("1" + keyEnter)
	term.expect("Which Brain project is")
	term.keys(keyEnter)
	term.expect("Include these Brain scopes")
	term.keys("\x03")

	if code := term.exit(done); code != int(exit.Interrupted) {
		t.Fatalf("Ctrl+C at the scopes = %d:\n%s", code, ansi.Strip(term.seen))
	}

	term.expect("hep: interrupted")

	if f.exists("repo/.brain.yaml") || strings.Contains(ansi.Strip(term.seen), "Brain was not set up") {
		t.Fatalf("an interrupted Brain offer:\n%s", ansi.Strip(term.seen))
	}

	f.tty = nil
	f.terminal = true

	// Take the matching project; untick /people/self; the team stays ticked.
	_, stderr, code := f.run("1\n\n4\n\n", "install", "gateway", "--auth", "key", "--harness", "claude-code")
	if code != 0 || !strings.Contains(stderr, "Initialize hep brain in") {
		t.Fatalf("interactive install = %d, %q", code, stderr)
	}

	var committed, personal struct {
		Project string
		Include []struct{ Scope string }
	}
	if err = yaml.Unmarshal([]byte(f.read("repo/.brain.yaml")), &committed); err != nil {
		t.Fatal(err)
	}

	if err = yaml.Unmarshal([]byte(f.read("repo/.brain.local.yaml")), &personal); err != nil {
		t.Fatal(err)
	}

	scopes := func(cfg struct {
		Project string
		Include []struct{ Scope string }
	},
	) []string {
		var out []string
		for _, s := range cfg.Include {
			out = append(out, s.Scope)
		}

		return out
	}

	if committed.Project != "repo" || !reflect.DeepEqual(scopes(committed), []string{"/company", "/projects/repo"}) ||
		!reflect.DeepEqual(scopes(personal), []string{"/teams/payments"}) {
		t.Errorf(
			".brain.yaml = %s\n.brain.local.yaml = %s",
			f.read("repo/.brain.yaml"),
			f.read("repo/.brain.local.yaml"),
		)
	}

	if !f.exists(filepath.Join("repo", "AGENTS.md")) {
		t.Error("the install did not sync Brain after init")
	}
}

// claudeFallbackList is the claudeModelList workspace with only the Claude
// models whose IDs contain keep (none when keep is empty).
func claudeFallbackList(keep string) string {
	entries := []string{
		`{"id":"gpt-5.5","display_name":"GPT-5.5","members":["openai/gpt-5.5"]}`,
		`{"id":"openai/gpt-5.5","model_slug":"gpt-5.5","owned_by":"openai","supported_endpoint_types":["openai"]}`,
	}

	switch keep {
	case "opus":
		entries = append(entries,
			`{"id":"claude-opus-5.5","model_slug":null,"name":"Claude Opus 5.5","owned_by":"anthropic"}`,
			`{"id":"claude-opus-4-8","model_slug":null,"name":"Claude Opus 4.8","owned_by":"anthropic"}`)
	case "haiku":
		entries = append(entries,
			`{"id":"claude-haiku-4-5-20251001","model_slug":null,"name":"Claude Haiku 4.5","owned_by":"anthropic"}`,
			`{"id":"claude-haiku-5","model_slug":null,"name":"Claude Haiku 5","owned_by":"anthropic"}`)
	}

	return `{"data":[` + strings.Join(entries, ",") + `]}`
}

// TestClaudeMissingFamiliesFallBack: a workspace serving one Claude family
// maps every alias to its newest model, so Claude Code's built-in Sonnet and
// Haiku rows and its background tasks still reach a served model, for an
// install and for --models-only.
func TestClaudeMissingFamiliesFallBack(t *testing.T) {
	t.Parallel()

	for family, newest := range map[string]string{"opus": "claude-opus-5.5", "haiku": "claude-haiku-5"} {
		t.Run(family, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.models = claudeFallbackList(family)

			_, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
				"--harness", "claude-code")
			if code != 0 {
				t.Fatalf("install: exit %d: %s", code, stderr)
			}

			if strings.Contains(stderr, "no Claude model") {
				t.Errorf("install warned of no Claude model: %s", stderr)
			}

			want := map[string]string{}
			for _, alias := range gateway.ClaudeAliases {
				want[alias.Variable] = newest
			}

			f.checkClaudeModels(want)

			f.write(claudeSettingsFile, "{}\n")

			if stdout, stderr, code := f.run("", "install", "gateway", "--harness", "claude-code", "--models-only",
				"--force"); code != 0 {
				t.Fatalf("--models-only = %d, %q, %q", code, stdout, stderr)
			}

			for _, alias := range gateway.ClaudeAliases {
				if got := f.claudeUserSettings().Env[alias.Variable]; got != newest {
					t.Errorf("--models-only: %s = %q, want %q", alias.Variable, got, newest)
				}
			}
		})
	}
}

// TestClaudeNoClaudeModelLeavesAliasesUnset: a workspace with no Claude
// model maps no alias, says the built-in rows won't work, and status
// reports nothing mapped.
func TestClaudeNoClaudeModelLeavesAliasesUnset(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeFallbackList("")

	_, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code")
	if code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	if strings.Count(stderr, "no Claude model") != 1 {
		t.Errorf("install stderr = %q, want one line saying the workspace has no Claude model", stderr)
	}

	f.checkClaudeModels(map[string]string{})

	stdout, stderr, code := f.run("", "status", "--json")
	if code != 0 {
		t.Fatalf("status = %d, %q", code, stderr)
	}

	var status struct {
		Gateway struct {
			Installs []struct {
				MappedModels []any `json:"mapped_models"`
			} `json:"installs"`
		} `json:"gateway"`
	}
	if err := sonic.Unmarshal([]byte(stdout), &status); err != nil {
		t.Fatal(err)
	}

	if len(status.Gateway.Installs) != 1 || len(status.Gateway.Installs[0].MappedModels) != 0 {
		t.Errorf("status = %s, want one install with no mapped models", stdout)
	}
}
