package cli_test

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// claudeDirectFile is the direct-session settings in the fixture.
const claudeDirectFile = ".claude/hep-direct.settings.json"

// claudeDirectWant is what a direct session overrides, as verified against
// Claude Code 2.1.309 (hepdevorg/planning#359): no apiKeyHelper, Anthropic's
// API, no gateway header, discovery or helper cache, no alias mappings and
// no extra /model rows.
var claudeDirectWant = map[string]any{
	"apiKeyHelper": "",
	"env": map[string]any{
		"ANTHROPIC_BASE_URL":                         "https://api.anthropic.com",
		"ANTHROPIC_CUSTOM_HEADERS":                   "",
		"CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "0",
		"CLAUDE_CODE_API_KEY_HELPER_TTL_MS":          "",
		"CLAUDE_CODE_MAX_CONTEXT_TOKENS":             "",
		"ANTHROPIC_DEFAULT_OPUS_MODEL":               "",
		"ANTHROPIC_DEFAULT_SONNET_MODEL":             "",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":              "",
		"ANTHROPIC_DEFAULT_MODEL":                    "",
	},
	"modelPicker": map[string]any{"options": []any{}, "replaceBuiltInOptions": false},
}

func (f *fixture) claudeDirect() map[string]any {
	f.t.Helper()

	var direct map[string]any
	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(claudeDirectFile)), &direct); err != nil {
		f.t.Fatal(err)
	}

	return direct
}

// TestClaudeDirectSession: a Claude Code install writes the direct-session
// settings, overriding every gateway value it put in the user settings;
// `hep claude --direct` starts claude with them (restoring them when they
// are gone, refusing when they were edited); a model refresh keeps them and
// uninstall removes them.
func TestClaudeDirectSession(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	before := f.snapshot()

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	direct := f.claudeDirect()
	if !reflect.DeepEqual(direct, claudeDirectWant) {
		t.Fatalf("direct settings = %v, want %v", direct, claudeDirectWant)
	}

	settings := f.claudeUserSettings()

	overridden, ok := direct["env"].(map[string]any)
	if !ok {
		t.Fatalf("direct settings env = %v", direct["env"])
	}

	for name := range settings.Env {
		if _, ok := overridden[name]; !ok {
			t.Errorf("the direct settings leave %s, which the install set, on the gateway", name)
		}
	}

	var written map[string]any
	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(claudeSettingsFile)), &written); err != nil {
		t.Fatal(err)
	}

	for name := range written {
		if _, ok := direct[name]; !ok && name != "extraKnownMarketplaces" && name != "enabledPlugins" {
			t.Errorf("the direct settings leave %s, which the install set, on the gateway", name)
		}
	}

	if info, err := os.Stat(f.path(claudeDirectFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("direct settings file = %v, %v; want mode 0600", info, err)
	}

	f.useDefaultEnvironment = true
	installed := f.snapshot()
	want := []string{
		f.path("bin/claude"), "claude", "--settings", f.path(claudeDirectFile), "-p", "say hi", "--model", "opus",
	}

	if stdout, stderr, code := f.run("", "claude", "--direct", "-p", "say hi", "--model", "opus"); code != 0 ||
		stdout != "" || stderr != "" || len(f.execs) != 1 || !slices.Equal(f.execs[0], want) {
		t.Fatalf("hep claude --direct = %d, %q, %q, ran %q; want %q", code, stdout, stderr, f.execs, want)
	}

	assertSame(t, installed, f.snapshot(), "hep claude --direct")

	if err := os.Remove(f.path(claudeDirectFile)); err != nil {
		t.Fatal(err)
	}

	if _, stderr, code := f.run("", "claude", "--direct"); code != 0 || !strings.Contains(stderr, "direct-session") ||
		len(f.execs) != 2 {
		t.Fatalf("hep claude --direct without the file = %d, %q, ran %q", code, stderr, f.execs)
	}

	assertSame(t, withoutManifest(installed), withoutManifest(f.snapshot()), "restoring the direct settings")

	f.write(claudeDirectFile, `{"apiKeyHelper": "mine"}`)

	if _, stderr, code := f.run("", "claude", "--direct"); code != 4 || !strings.Contains(stderr, "--force") ||
		len(f.execs) != 2 {
		t.Fatalf("hep claude --direct with an edited file = %d, %q, ran %q", code, stderr, f.execs)
	}

	f.useDefaultEnvironment = false

	reinstall := []string{"install", "gateway", "--auth", "key", "--harness", "claude-code", "--yes", "--force"}
	if _, stderr, code := f.run("", reinstall...); code != 0 {
		t.Fatalf("install --force: exit %d: %s", code, stderr)
	}

	if _, stderr, code := f.run("", "install", "gateway", "--harness", "claude-code", "--models-only"); code != 0 ||
		!reflect.DeepEqual(f.claudeDirect(), claudeDirectWant) {
		t.Fatalf("--models-only = %d, %q; direct settings %v", code, stderr, f.claudeDirect())
	}

	if _, stderr, code := f.run("", "uninstall", "gateway", "--harness", "claude-code", "--yes",
		"--logout"); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, stderr)
	}

	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall")
}

// TestClaudeDirectAfterUpgrade: an install from a hep without direct-session
// settings gets them, recorded, on the first `hep claude --direct`, so
// uninstall removes them.
func TestClaudeDirectAfterUpgrade(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	before := f.snapshot()

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	f.editManifest(func(manifest *gateway.Manifest) {
		delete(manifest.Installs["gateway/qa/claude-code"].Files, f.path(claudeDirectFile))
	})

	if err := os.Remove(f.path(claudeDirectFile)); err != nil {
		t.Fatal(err)
	}

	f.useDefaultEnvironment = true

	want := []string{f.path("bin/claude"), "claude", "--settings", f.path(claudeDirectFile)}
	if _, stderr, code := f.run("", "claude", "--direct"); code != 0 || len(f.execs) != 1 ||
		!slices.Equal(f.execs[0], want) || !reflect.DeepEqual(f.claudeDirect(), claudeDirectWant) {
		t.Fatalf("hep claude --direct after an upgrade = %d, %q, ran %q", code, stderr, f.execs)
	}

	if _, stderr, code := f.run("", "--qa", "uninstall", "gateway", "--harness", "claude-code", "--yes",
		"--logout"); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, stderr)
	}

	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall")
}

// TestClaudeDirectConfigDir: under CLAUDE_CONFIG_DIR the direct-session
// settings sit next to that directory's settings, and a symlink to the
// directory reaches the same install.
func TestClaudeDirectConfigDir(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = claudeModelList
	f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path("config/claude")}

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	if f.exists(claudeDirectFile) || !f.exists("config/claude/hep-direct.settings.json") {
		t.Fatal("the direct settings are not next to CLAUDE_CONFIG_DIR's settings")
	}

	if err := os.Symlink(f.path("config/claude"), f.path("alias")); err != nil {
		t.Fatal(err)
	}

	f.useDefaultEnvironment = true

	for _, dir := range []string{"config/claude", "alias"} {
		f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path(dir)}
		f.execs = nil

		want := []string{f.path("bin/claude"), "claude", "--settings", f.path(dir + "/hep-direct.settings.json")}
		if _, stderr, code := f.run("", "claude", "--direct"); code != 0 || len(f.execs) != 1 ||
			!slices.Equal(f.execs[0], want) {
			t.Errorf("hep claude --direct in %s = %d, %q, ran %q; want %q", dir, code, stderr, f.execs, want)
		}
	}
}

// TestClaudeRefusesHepFlags: hep's --qa and --json mean nothing to a Claude
// Code session; before or after `claude` they are refused, never handed to
// claude, and --direct is never dropped.
func TestClaudeRefusesHepFlags(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.useDefaultEnvironment = true

	for _, args := range [][]string{
		{"--qa", "claude", "--direct"},
		{"--json", "claude", "--direct", "-p", "say hi"},
		{"claude", "--direct", "--json"},
		{"claude", "--qa=true"},
	} {
		if _, stderr, code := f.run("", args...); code != 2 || len(f.execs) != 0 {
			t.Errorf("hep %q = %d, %q, ran %q; want exit 2", args, code, stderr, f.execs)
		}
	}

	if _, stderr, _ := f.run("", "--json", "claude"); !strings.HasPrefix(stderr, `{"error"`) {
		t.Errorf("hep --json claude did not report its error as JSON: %q", stderr)
	}
}

// TestClaudeWithoutDirect: plain `hep claude` starts claude with exactly
// the arguments given (`--` hands it hep's own flag), and --direct without
// a Claude Code install refuses and starts nothing.
func TestClaudeWithoutDirect(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.useDefaultEnvironment = true
	before := f.snapshot()
	claude := f.path("bin/claude")

	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"claude"}, []string{claude, "claude"}},
		{[]string{"claude", "-p", "say hi"}, []string{claude, "claude", "-p", "say hi"}},
		{[]string{"claude", "--help"}, []string{claude, "claude", "--help"}},
		{[]string{"claude", "--", "--direct", "--help"}, []string{claude, "claude", "--direct", "--help"}},
	} {
		f.execs = nil

		_, stderr, code := f.run("", c.args...)
		if code != 0 || len(f.execs) != 1 || !slices.Equal(f.execs[0], c.want) {
			t.Errorf("hep %q = %d, %q, ran %q; want %q", c.args, code, stderr, f.execs, c.want)
		}
	}

	f.execs = nil

	_, stderr, code := f.run("", "claude", "--direct")
	if code != 3 || !strings.Contains(stderr, "no user-scope hepos Gateway install") || len(f.execs) != 0 {
		t.Errorf("hep claude --direct without an install = %d, %q, ran %q", code, stderr, f.execs)
	}

	assertSame(t, before, f.snapshot(), "hep claude")
}
