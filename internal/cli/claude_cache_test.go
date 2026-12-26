package cli_test

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"
)

// planList is a workspace whose Claude models the person's own plan pays for.
const planList = `{"data":[
 {"id":"claude-opus-5.6","model_slug":null,"name":"Claude Opus 5.6","hep_credential":{"provider":"anthropic","connection_id":"conn_1","billing":"provider_subscription"}},
 {"id":"claude-haiku-5.5","model_slug":null,"name":"Claude Haiku 5.5","hep_credential":{"provider":"anthropic","connection_id":"conn_1","billing":"provider_subscription"}},
 {"id":"gpt-5.5","model_slug":null,"name":"GPT-5.5","hep_credential":{"provider":"openai","billing":"hepos_credits"}}
]}`

// withVirtual is planList with a virtual model that credential pays for.
func withVirtual(name, credential string) string {
	return strings.Replace(planList, `{"data":[`,
		`{"data":[{"id":"hep/virtual/`+name+`","name":"`+name+`","hep_credential":{`+credential+`}},`, 1)
}

const (
	cacheOffer = "keep your conversation cached for an hour, not 5 minutes"
	cacheNote  = "Claude Code can keep your conversation cached for an hour"
	cacheHour  = `"promptCacheTtl": "1h"`
)

func (f *fixture) installClaudeAnswering(answer string, args ...string) string {
	f.t.Helper()

	f.terminal = answer != ""

	_, stderr, code := f.run(answer, append([]string{"install", "--harness", "claude-code"}, args...)...)
	if code != 0 {
		f.t.Fatalf("install %v = %d, %q", args, code, stderr)
	}

	return stderr
}

// TestClaudeCacheOffer: only a yes in a terminal gives Claude Code the one-hour
// cache, it goes with the plan that pays for it, and uninstall takes it out.
func TestClaudeCacheOffer(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.models = planList

	for _, args := range [][]string{{"--yes"}, {"--json"}, {"--dry-run", "--yes"}} {
		if stderr := f.installClaudeAnswering("", args...); strings.Count(stderr, cacheNote) != 1 ||
			strings.Contains(f.read(claudeSettingsFile), "promptCacheTtl") {
			t.Errorf("%v: %q", args, stderr)
		}
	}

	if stderr := f.installClaudeAnswering("n\n"); !strings.Contains(stderr, cacheOffer) ||
		strings.Contains(f.read(claudeSettingsFile), "promptCacheTtl") {
		t.Errorf("no: %q", stderr)
	}

	f.installClaudeAnswering("y\n")

	if !strings.Contains(f.read(claudeSettingsFile), cacheHour) {
		t.Fatalf("yes left the settings at %s", f.read(claudeSettingsFile))
	}

	if stderr := f.installClaudeAnswering("", "--yes"); strings.Contains(stderr, "cached for an hour") ||
		!strings.Contains(f.read(claudeSettingsFile), cacheHour) {
		t.Errorf("once agreed: %q", stderr)
	}

	// Another payer: the hour would cost them more.
	f.models = strings.Replace(
		planList,
		`"conn_1","billing":"provider_subscription"`,
		`"conn_1","billing":"provider_account"`,
		1,
	)
	f.refreshClaude()

	if strings.Contains(f.read(claudeSettingsFile), "promptCacheTtl") {
		t.Error("the refresh kept the hour with another payer")
	}

	// Virtual models on the same plan, or on an OpenAI connection, change nothing.
	for _, models := range []string{
		withVirtual("anthropic-coding", `"provider":"anthropic","connection_id":"conn_1","billing":"provider_subscription"`),
		withVirtual("team-gpt", `"provider":"openai","connection_id":"conn_2","billing":"provider_account"`),
	} {
		f.models = models
		f.installClaudeAnswering("y\n")

		if !strings.Contains(f.read(claudeSettingsFile), cacheHour) {
			t.Errorf("not set with %s", models)
		}
	}

	f.models = withVirtual("team-coder", `"provider":"anthropic","billing":"hepos_credits"`)
	f.refreshClaude()

	if strings.Contains(f.read(claudeSettingsFile), "promptCacheTtl") {
		t.Error("the refresh kept the hour with a virtual model on credits")
	}

	f.models = planList
	f.installClaudeAnswering("y\n")
	f.mustRun("", "uninstall", "--yes", "--harness", "claude-code")

	if f.exists(claudeSettingsFile) && strings.Contains(f.read(claudeSettingsFile), "promptCacheTtl") {
		t.Error("uninstall kept the hour")
	}
}

// TestClaudeCacheNotOffered: with another payer, or a lifetime the person chose,
// hep says nothing and changes nothing.
func TestClaudeCacheNotOffered(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct{ models, settings, variable string }{
		"one other payer":            {models: strings.Replace(planList, `"conn_1","billing":"provider_subscription"`, `"conn_1","billing":"hepos_credits"`, 1)},
		"several connections":        {models: strings.Replace(planList, `"connection_id":"conn_1",`, "", 1)},
		"a virtual model on credits": {models: withVirtual("team-coder", `"provider":"anthropic","billing":"hepos_credits"`)},
		"no Claude model":            {models: `{"data":[{"id":"gpt-5.5","hep_credential":{"provider":"openai","billing":"provider_subscription"}}]}`},
		"a gateway before":           {models: strings.ReplaceAll(planList, `,"hep_credential":{"provider":"anthropic","connection_id":"conn_1","billing":"provider_subscription"}`, "")},
		"their setting":              {models: planList, settings: `{"promptCacheTtl": "5m"}`},
		"their settings env":         {models: planList, settings: `{"env": {"CLAUDE_CODE_PROMPT_CACHE_TTL": "5m"}}`},
		"their environment":          {models: planList, variable: "FORCE_PROMPT_CACHING_5M"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.login()
			f.models = c.models

			if c.settings != "" {
				f.write(claudeSettingsFile, c.settings)
			}

			if c.variable != "" {
				f.env = map[string]string{c.variable: "1"}
			}

			if stderr := f.installClaudeAnswering("y\n"); strings.Contains(stderr, "cached for an hour") ||
				strings.Contains(f.read(claudeSettingsFile), cacheHour) {
				t.Errorf("offered: %q", stderr)
			}
		})
	}
}

// TestClaudeCacheKeepsThePersons: a lifetime the person changes after hep's is
// theirs: no refresh, install or uninstall touches or reports it.
func TestClaudeCacheKeepsThePersons(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.models = planList
	f.installClaudeAnswering("y\n")
	f.write(claudeSettingsFile, strings.Replace(f.read(claudeSettingsFile), cacheHour, `"promptCacheTtl": "5m"`, 1))

	if status := f.mustRun("", "status"); strings.Contains(status, "modified") {
		t.Errorf("status calls it drift:\n%s", status)
	}

	f.refreshClaude()
	f.installClaudeAnswering("y\n", "--force")
	f.mustRun("", "uninstall", "--yes", "--harness", "claude-code")

	if !strings.Contains(f.read(claudeSettingsFile), `"promptCacheTtl": "5m"`) {
		t.Errorf("hep changed the person's lifetime: %s", f.read(claudeSettingsFile))
	}
}

// TestClaudeCacheDeleted: deleting hep's lifetime turns it off: neither a refresh
// nor an install without a terminal writes it back, only another yes does.
func TestClaudeCacheDeleted(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.models = planList
	f.installClaudeAnswering("y\n")
	f.mustRun("", "gateway", "refresh", "--harness", "claude-code")

	before := f.read(claudeSettingsFile)
	if !strings.Contains(before, cacheHour) {
		t.Fatalf("the refresh took the hour out: %s", before)
	}

	var settings map[string]any
	if err := sonic.Unmarshal([]byte(before), &settings); err != nil {
		t.Fatal(err)
	}

	delete(settings, "promptCacheTtl")

	content, err := sonic.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}

	f.write(claudeSettingsFile, string(content))

	if status := f.mustRun("", "status"); strings.Contains(status, "modified") {
		t.Errorf("status calls it drift:\n%s", status)
	}

	f.refreshClaude()

	if stderr := f.installClaudeAnswering("", "--yes"); !strings.Contains(stderr, cacheNote) ||
		strings.Contains(stderr, "edited") {
		t.Errorf("--yes: %q", stderr)
	}

	if strings.Contains(f.read(claudeSettingsFile), "promptCacheTtl") {
		t.Fatalf("hep wrote the deleted hour back: %s", f.read(claudeSettingsFile))
	}

	if f.installClaudeAnswering("y\n"); !strings.Contains(f.read(claudeSettingsFile), cacheHour) {
		t.Error("another yes did not set the hour")
	}
}
