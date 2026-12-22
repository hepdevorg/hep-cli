package cli_test

import (
	"strings"
	"testing"
)

const contextVariable = "CLAUDE_CODE_MAX_CONTEXT_TOKENS"

// contextList is a workspace whose smallest window is a Claude model's, and
// whose smallest other one is too small for Claude Code.
const contextList = `{"data":[
 {"id":"claude-haiku-4.5","model_slug":null,"name":"Claude Haiku 4.5","context_length":100000},
 {"id":"gpt-5.5","model_slug":null,"name":"GPT-5.5","context_length":400000},
 {"id":"local/kimi","model_slug":null,"name":"Kimi","context_length":262144},
 {"id":"local/tiny","model_slug":null,"name":"Tiny","context_length":8192},
 {"id":"local/unknown","model_slug":null,"name":"Unknown"}
]}`

func (f *fixture) installClaudeKey(args ...string) (stdout, stderr string) {
	f.t.Helper()

	stdout, stderr, code := f.run(testKey, append([]string{
		"install", "gateway", "--auth", "key", "--key-stdin", "--yes", "--harness", "claude-code",
	}, args...)...)
	if code != 0 {
		f.t.Fatalf("install = %d, %q", code, stderr)
	}

	return stdout, stderr
}

func (f *fixture) refreshClaude() (stdout, stderr string) {
	f.t.Helper()

	stdout, stderr, code := f.run("", "install", "gateway", "--harness", "claude-code", "--models-only")
	if code != 0 {
		f.t.Fatalf("--models-only = %d, %q", code, stderr)
	}

	return stdout, stderr
}

func (f *fixture) wantContext(want string) {
	f.t.Helper()

	if got := f.claudeUserSettings().Env[contextVariable]; got != want {
		f.t.Errorf("%s = %q, want %q", contextVariable, got, want)
	}
}

// TestClaudeContext: Claude Code gets the smallest usable window of the models
// it does not know, a refresh keeps it current, and it goes with the models and
// with the install.
func TestClaudeContext(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = contextList
	before := f.snapshot()

	if stdout, _ := f.installClaudeKey(); !strings.Contains(stdout, "262144-token context window") ||
		!strings.Contains(stdout, "Kimi") {
		t.Errorf("the install does not name the window: %s", stdout)
	}

	f.wantContext("262144")

	f.models = strings.Replace(contextList, "262144", "131072", 1)
	if stdout, _ := f.refreshClaude(); !strings.Contains(stdout, "131072-token context") {
		t.Errorf("--models-only: %s", stdout)
	}

	f.wantContext("131072")

	// Only Claude models with a known window are left.
	f.models = strings.NewReplacer(`,"context_length":400000`, "", `,"context_length":262144`, "").Replace(contextList)
	f.refreshClaude()
	f.wantContext("")

	f.models = contextList
	f.refreshClaude()
	f.wantContext("262144")

	f.mustRun("", "uninstall", "gateway", "--yes", "--logout")
	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall")
}

// TestClaudeContextKeepsThePersons: a window the person set, before or after
// hep's, in settings or the environment, is never changed, reported or removed.
func TestClaudeContextKeepsThePersons(t *testing.T) {
	t.Parallel()

	mine := `{"env": {"` + contextVariable + `": "90000"}}`

	t.Run("before", func(t *testing.T) {
		t.Parallel()

		f := newFixture(t)
		f.models = contextList
		f.write(claudeSettingsFile, mine)
		f.installClaudeKey("--force")
		f.wantContext("90000")
		f.refreshClaude()
		f.wantContext("90000")
		f.mustRun("", "uninstall", "gateway", "--yes")
		f.wantContext("90000")
	})

	t.Run("after", func(t *testing.T) {
		t.Parallel()

		f := newFixture(t)
		f.models = contextList
		f.installClaudeKey()
		f.write(claudeSettingsFile, strings.Replace(f.read(claudeSettingsFile), `"262144"`, `"90000"`, 1))

		if status := f.mustRun("", "status"); strings.Contains(status, "modified") {
			t.Errorf("status calls the person's window drift:\n%s", status)
		}

		f.models = strings.Replace(contextList, "GPT-5.5", "GPT 5.5", 1)
		f.refreshClaude()
		f.wantContext("90000")
		f.mustRun("", "uninstall", "gateway", "--yes")
		f.wantContext("90000")
	})

	t.Run("exported", func(t *testing.T) {
		t.Parallel()

		f := newFixture(t)
		f.models = contextList
		f.env = map[string]string{contextVariable: "90000"}
		f.installClaudeKey()
		f.wantContext("")
	})

	t.Run("project", func(t *testing.T) {
		t.Parallel()

		f := newFixture(t)
		f.models = contextList
		f.installClaudeKey("--scope", "project")

		project := "project/.claude/settings.local.json"
		if !strings.Contains(f.read(project), contextVariable) {
			t.Fatalf("project settings:\n%s", f.read(project))
		}

		f.write(claudeSettingsFile, mine)
		f.refreshClaude()

		if strings.Contains(f.read(project), contextVariable) {
			t.Errorf("the project outranks the person's window:\n%s", f.read(project))
		}
	})
}

// TestClaudeContextWithoutCompaction: while compaction is off the setting would
// shrink Claude models too, so hep withdraws it and says so.
func TestClaudeContextWithoutCompaction(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = contextList
	f.installClaudeKey()

	settings := f.read(claudeSettingsFile)
	f.write(claudeSettingsFile, strings.Replace(settings, `"env": {`, `"env": {"DISABLE_COMPACT": "1",`, 1))

	if _, stderr := f.refreshClaude(); !strings.Contains(stderr, "DISABLE_COMPACT") {
		t.Errorf("--models-only did not say why: %q", stderr)
	}

	f.wantContext("")

	f.write(claudeSettingsFile, strings.Replace(f.read(claudeSettingsFile), `"DISABLE_COMPACT": "1"`,
		`"DISABLE_COMPACT": "0"`, 1))
	f.refreshClaude()
	f.wantContext("262144")
}
